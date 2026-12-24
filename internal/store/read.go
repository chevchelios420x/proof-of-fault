package store

import (
	"database/sql"
	"sort"
	"time"
)

// Evaluations stream the samples zone by zone (or hour by hour) instead of
// loading whole measurements: a 24/7 measurement has millions of rows.

// zonesOf lists the series of a session without scanning all its rows.
func zonesOf(query func(string, ...any) (*sql.Rows, error), id int64) ([]string, error) {
	rows, err := query(`WITH RECURSIVE z(k) AS (SELECT MIN(zone) FROM sample WHERE session_id=?1 UNION ALL
		SELECT (SELECT MIN(zone) FROM sample WHERE session_id=?1 AND zone>k) FROM z WHERE k IS NOT NULL)
		SELECT k FROM z WHERE k IS NOT NULL`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var z string
		if err := rows.Scan(&z); err != nil {
			return nil, err
		}
		out = append(out, z)
	}
	return out, rows.Err()
}

// SampleZones returns the series keys of a session.
func (s *Store) SampleZones(id int64) ([]string, error) {
	s.flush()
	return zonesOf(s.ro.Query, id)
}

// EachZoneSample calls fn with every sample of one series within [from, to)
// (unix ns) in time order; us < 0 = loss.
func (s *Store) EachZoneSample(id int64, zone string, from, to int64, fn func(ns, us int64)) error {
	rows, err := s.ro.Query(`SELECT ts_ns, COALESCE(rtt_us,-1) FROM sample WHERE session_id=? AND zone=? AND ts_ns>=? AND ts_ns<? ORDER BY ts_ns`, id, zone, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ns, us int64
	for rows.Next() {
		if err := rows.Scan(&ns, &us); err != nil {
			return err
		}
		fn(ns, us)
	}
	return rows.Err()
}

// SampleRange returns the time of the first and last sample (unix ns).
func (s *Store) SampleRange(id int64) (first, last int64, err error) {
	zones, err := s.SampleZones(id)
	if err != nil {
		return 0, 0, err
	}
	for _, z := range zones {
		var a, b int64
		if err := s.ro.QueryRow(`SELECT (SELECT MIN(ts_ns) FROM sample WHERE session_id=?1 AND zone=?2), (SELECT MAX(ts_ns) FROM sample WHERE session_id=?1 AND zone=?2)`, id, z).Scan(&a, &b); err != nil {
			return 0, 0, err
		}
		if first == 0 || a < first {
			first = a
		}
		last = max(last, b)
	}
	return first, last, nil
}

// EachSample calls fn with all samples of a session from the given time (unix
// ns) on in time order.
func (s *Store) EachSample(id, from int64, fn func(Sample) error) error {
	zones, err := s.SampleZones(id)
	if err != nil {
		return err
	}
	first, last, err := s.SampleRange(id)
	if err != nil {
		return err
	}
	step := int64(time.Hour)
	var buf []Sample
	for t := max(first, from); t <= last; t += step {
		buf = buf[:0]
		for _, z := range zones {
			err := s.EachZoneSample(id, z, t, t+step, func(ns, us int64) {
				x := Sample{SessionID: id, Zone: z, At: time.Unix(0, ns), RTT: -1}
				if us >= 0 {
					x.RTT = time.Duration(us) * time.Microsecond
				}
				buf = append(buf, x)
			})
			if err != nil {
				return err
			}
		}
		sort.SliceStable(buf, func(i, j int) bool { return buf[i].At.Before(buf[j].At) })
		for _, x := range buf {
			if err := fn(x); err != nil {
				return err
			}
		}
	}
	return nil
}

// Samples returns all samples of a session in time order.
func (s *Store) Samples(id int64) ([]Sample, error) { return s.SamplesSince(id, 0) }

// SamplesSince returns the samples of a session from t (unix ms) on.
func (s *Store) SamplesSince(id int64, t int64) ([]Sample, error) {
	var out []Sample
	err := s.EachSample(id, t*1e6, func(x Sample) error { out = append(out, x); return nil })
	return out, err
}

// PreviousSession returns the session that id continues (a continuous
// measurement is split daily: one ends exactly when the next begins), 0 = none.
func (s *Store) PreviousSession(id int64) int64 {
	var p int64
	s.ro.QueryRow(`SELECT p.id FROM session p JOIN session c ON p.ended_ns=c.started_ns AND p.target=c.target AND p.id<c.id WHERE c.id=?`, id).Scan(&p)
	return p
}

// SessionsBetween returns the sessions that overlap [from, to) (unix ms),
// oldest first, with the network snapshot of the newest one that has any.
func (s *Store) SessionsBetween(from, to int64) ([]SessionInfo, error) {
	s.flush()
	all, err := s.Sessions()
	if err != nil {
		return nil, err
	}
	var out []SessionInfo
	for i := len(all) - 1; i >= 0; i-- {
		x := all[i]
		if x.StartedAt < to && (x.EndedAt == 0 || x.EndedAt >= from) {
			out = append(out, x)
		}
	}
	for i := len(out) - 1; i >= 0; i-- {
		if full, err := s.Session(out[i].ID); err == nil && len(full.NetInfo) > 0 {
			out[i].NetInfo = full.NetInfo
			break
		}
	}
	return out, nil
}

// LastPath returns IP and route (JSON) of the latest measurement of target.
func (s *Store) LastPath(target string) (ip, hops string) {
	s.ro.QueryRow(`SELECT s.target_ip, p.hops FROM session s JOIN path_snapshot p ON p.session_id=s.id
		WHERE s.target=? ORDER BY p.ts_ns DESC LIMIT 1`, target).Scan(&ip, &hops)
	return
}

// Resume returns the target of the measurement that should run ("" = none):
// set while the user wants to measure, so it continues after a restart.
func (s *Store) Resume() string {
	var t string
	s.ro.QueryRow(`SELECT value FROM setting WHERE key='resume'`).Scan(&t)
	return t
}

// SetResume remembers the target of the wanted measurement ("" = stopped).
func (s *Store) SetResume(target string) error {
	_, err := s.db.Exec(`INSERT INTO setting(key, value) VALUES('resume', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, target)
	return err
}

// CopyNote gives session to the comment of session from.
func (s *Store) CopyNote(from, to int64) {
	s.enqueue(op{q: `UPDATE session SET note=(SELECT note FROM session WHERE id=?) WHERE id=?`, args: []any{from, to}})
}
