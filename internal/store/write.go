package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"modernc.org/sqlite"
)

// The measurement never waits for the database: samples, events and
// incidents are queued and written once per second in one transaction. If
// writing fails (disk full, file locked) everything stays queued in order
// and is written as soon as it works again.

// op is one queued write: a sample (q == "") or any other statement.
type op struct {
	sample Sample
	q      string
	args   []any
}

// maxPending limits the queue while nothing can be written (about one day
// with six measuring points).
const maxPending = 500_000

// AddSample queues a sample; it is written within one second.
func (s *Store) AddSample(x Sample) { s.enqueue(op{sample: x}) }

func (s *Store) enqueue(o op) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) >= maxPending && o.q == "" {
		s.dropped++
		return // keep events and incidents, give up single samples
	}
	s.pending = append(s.pending, o)
}

// WriteError returns the current write problem (nil = everything is stored).
func (s *Store) WriteError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeErr
}

func (s *Store) flushLoop() {
	defer s.wg.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.flush()
		case <-s.stop:
			s.flush()
			return
		}
	}
}

func (s *Store) flush() {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	s.mu.Lock()
	batch := s.pending
	s.pending = nil
	s.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	err := s.write(batch)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.pending = append(batch, s.pending...)
		if s.writeErr == nil {
			log.Printf("Datenbank: Schreiben fehlgeschlagen, wird wiederholt: %v", err)
		}
	} else if s.writeErr != nil {
		log.Printf("Datenbank: Schreiben funktioniert wieder, %d Einträge nachgetragen, %d verworfen", len(batch), s.dropped)
		s.dropped = 0
	}
	s.writeErr = err
}

func (s *Store) write(batch []op) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO sample(session_id, zone, ts_ns, rtt_us) VALUES(?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, o := range batch {
		if o.q == "" {
			var rtt any
			if o.sample.RTT >= 0 {
				rtt = o.sample.RTT.Microseconds()
			}
			_, err = stmt.Exec(o.sample.SessionID, o.sample.Zone, o.sample.At.UnixNano(), rtt)
		} else {
			_, err = tx.Exec(o.q, o.args...)
		}
		if err != nil {
			if !permanent(err) {
				return err
			}
			log.Printf("Datenbank: Eintrag übersprungen: %v", err)
		}
	}
	return tx.Commit()
}

// permanent reports whether repeating a statement cannot help (faulty data,
// not a problem of the disk or a lock).
func permanent(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code() & 0xff {
	case 1, 18, 19, 20, 25: // ERROR, TOOBIG, CONSTRAINT, MISMATCH, RANGE
		return true
	}
	return false
}

// closeAborted ends sessions whose process vanished (crash, power loss,
// logoff) at their last stored sample. Otherwise they would count as running
// forever, with ever-growing duration and outages.
func (s *Store) closeAborted() error {
	rows, err := s.db.Query(`SELECT id, started_ns FROM session WHERE ended_ns IS NULL`)
	if err != nil {
		return err
	}
	open := map[int64]int64{}
	for rows.Next() {
		var id, st int64
		if err := rows.Scan(&id, &st); err != nil {
			rows.Close()
			return err
		}
		open[id] = st
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for id, st := range open {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		end, err := closeAt(tx, id, st)
		if err == nil {
			_, err = tx.Exec(`INSERT INTO event(id, session_id, ts_ns, kind, severity, title, detail) VALUES(?,?,?,'session','warn',?,?)`,
				s.lastEvent.Add(1), id, end, "Messung unerwartet beendet",
				"Das Programm wurde ohne reguläres Ende abgebrochen (z. B. Stromausfall, Absturz, Abmeldung, Neustart). Als Ende gilt der letzte gespeicherte Messwert.")
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// closeAt ends session id one second after its last sample (or at start).
func closeAt(tx *sql.Tx, id, start int64) (int64, error) {
	zones, err := zonesOf(tx.Query, id)
	if err != nil {
		return 0, err
	}
	end := start
	for _, z := range zones {
		var last int64
		if err := tx.QueryRow(`SELECT MAX(ts_ns) FROM sample WHERE session_id=? AND zone=?`, id, z).Scan(&last); err != nil {
			return 0, err
		}
		end = max(end, last+int64(time.Second))
	}
	if _, err := tx.Exec(`UPDATE outage SET end_ns=MAX(start_ns,?) WHERE session_id=? AND end_ns IS NULL`, end, id); err != nil {
		return 0, err
	}
	_, err = tx.Exec(`UPDATE session SET ended_ns=? WHERE id=?`, end, id)
	return end, err
}

// DeleteSession removes a session. It disappears at once; its rows are
// deleted in small steps in the background so that a running measurement is
// not blocked. The file keeps its size, the space is reused.
func (s *Store) DeleteSession(id int64) error {
	s.flush()
	if _, err := s.db.Exec(`DELETE FROM session WHERE id=?`, id); err != nil {
		return err
	}
	select {
	case <-s.stop:
		return nil // the rest is removed at the next start
	default:
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.purge(id) }()
	return nil
}

func (s *Store) purge(id int64) {
	for _, t := range sessionTables {
		for {
			select {
			case <-s.stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			r, err := s.db.Exec(`DELETE FROM `+t+` WHERE rowid IN (SELECT rowid FROM `+t+` WHERE session_id=? LIMIT 5000)`, id)
			if err != nil {
				log.Printf("Löschen von Messung #%d: %v", id, err)
				return
			}
			if n, _ := r.RowsAffected(); n == 0 {
				break
			}
		}
	}
}

// purgeOrphans finishes interrupted deletions and imports.
func (s *Store) purgeOrphans() {
	seen := map[int64]bool{}
	for _, t := range sessionTables {
		rows, err := s.ro.Query(`WITH RECURSIVE i(x) AS (SELECT MIN(session_id) FROM ` + t + ` UNION ALL
			SELECT (SELECT MIN(session_id) FROM ` + t + ` WHERE session_id>x) FROM i WHERE x IS NOT NULL)
			SELECT x FROM i WHERE x IS NOT NULL AND x NOT IN (SELECT id FROM session)`)
		if err != nil {
			log.Printf("Aufräumen %s: %v", t, err)
			continue
		}
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				seen[id] = true
			}
		}
		rows.Close()
	}
	for id := range seen {
		s.purge(id)
	}
}

// DeleteSessionsBefore removes sessions that ended before t and returns how
// many.
func (s *Store) DeleteSessionsBefore(t time.Time) (int, error) {
	rows, err := s.ro.Query(`SELECT id FROM session WHERE ended_ns < ?`, t.UnixNano())
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for i, id := range ids {
		if err := s.DeleteSession(id); err != nil {
			return i, fmt.Errorf("Messung #%d: %w", id, err)
		}
	}
	return len(ids), nil
}
