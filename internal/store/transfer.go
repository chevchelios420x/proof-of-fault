package store

import (
	"archive/zip"
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// A session export (".pof") is a ZIP with one JSON-lines file per table and
// a manifest with SHA-256 checksums. Line 1 of a table file lists the
// columns, every further line holds the values of one row. Columns are
// matched by name on import, so exports of older and newer versions can be
// read on Windows and Linux alike.

// ExportFormat identifies session exports.
const ExportFormat = "proof-of-fault-session"

// sessionTables are the tables that belong to a session (besides session).
var sessionTables = []string{"path_snapshot", "sample", "event", "incident", "docsis_snapshot", "outage"}

// Manifest describes an export.
type Manifest struct {
	Format     string            `json:"format"`
	Version    int               `json:"version"`
	App        string            `json:"app"` // exporting program and version
	ExportedAt int64             `json:"exportedAt"`
	Session    SessionInfo       `json:"session"`
	Rows       map[string]int    `json:"rows"`
	SHA256     map[string]string `json:"sha256"`
}

// ExportSession writes session id as ZIP to w.
func (s *Store) ExportSession(w io.Writer, id int64, app string) error {
	s.flush()
	info, err := s.Session(id)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(w)
	m := Manifest{Format: ExportFormat, Version: 1, App: app, ExportedAt: time.Now().UnixMilli(), Session: info,
		Rows: map[string]int{}, SHA256: map[string]string{}}
	dump := func(table, where string) error {
		f, err := zw.Create(table + ".jsonl")
		if err != nil {
			return err
		}
		h := sha256.New()
		bw := bufio.NewWriter(io.MultiWriter(f, h))
		n, err := s.dumpTable(bw, table, where, id)
		if err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
		if err := bw.Flush(); err != nil {
			return err
		}
		m.Rows[table], m.SHA256[table+".jsonl"] = n, hex.EncodeToString(h.Sum(nil))
		return nil
	}
	if err := dump("session", "id=?"); err != nil {
		return err
	}
	for _, t := range sessionTables {
		if err := dump(t, "session_id=?"); err != nil {
			return err
		}
	}
	f, err := zw.Create("manifest.json")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return err
	}
	return zw.Close()
}

func (s *Store) dumpTable(w io.Writer, table, where string, id int64) (int, error) {
	rows, err := s.ro.Query(`SELECT * FROM `+table+` WHERE `+where, id)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	enc := json.NewEncoder(w)
	if err := enc.Encode(cols); err != nil {
		return 0, err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	n := 0
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b)
			}
		}
		if err := enc.Encode(vals); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// ReadManifest returns the manifest of an export without importing it.
func ReadManifest(r io.ReaderAt, size int64) (Manifest, error) {
	var m Manifest
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return m, fmt.Errorf("keine gültige Export-Datei: %w", err)
	}
	f, err := zr.Open("manifest.json")
	if err != nil {
		return m, fmt.Errorf("keine proof-of-fault-Export-Datei (manifest.json fehlt)")
	}
	defer f.Close()
	if err := json.NewDecoder(f).Decode(&m); err != nil {
		return m, err
	}
	if m.Format != ExportFormat {
		return m, fmt.Errorf("unbekanntes Format %q", m.Format)
	}
	return m, nil
}

// ImportSession reads an export and stores it as a new session. Checksums
// are verified first (they reveal damaged files; they are no protection
// against deliberate forgery). Rows are written in small steps so that a
// running measurement continues; the session becomes visible at the end.
func (s *Store) ImportSession(r io.ReaderAt, size int64) (int64, error) {
	m, err := ReadManifest(r, size)
	if err != nil {
		return 0, err
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return 0, err
	}
	for _, t := range append([]string{"session"}, sessionTables...) {
		name := t + ".jsonl"
		f, err := zr.Open(name)
		if err != nil {
			return 0, fmt.Errorf("%s fehlt in der Export-Datei", name)
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return 0, fmt.Errorf("%s: Datei beschädigt: %w", name, err)
		}
		if m.SHA256[name] != hex.EncodeToString(h.Sum(nil)) {
			return 0, fmt.Errorf("Prüfsumme von %s stimmt nicht – Datei beschädigt oder verändert", name)
		}
	}
	var dup int64
	s.ro.QueryRow(`SELECT id FROM session WHERE target=? AND target_ip=? AND started_ns/1000000=?`, m.Session.Target, m.Session.TargetIP, m.Session.StartedAt).Scan(&dup)
	if dup != 0 {
		return 0, fmt.Errorf("diese Messung ist schon als #%d vorhanden. Enthält die Datei einen neueren Stand, bitte zuerst #%d löschen und dann erneut importieren", dup, dup)
	}
	id, err := s.newSessionID()
	if err != nil {
		return 0, err
	}
	for _, t := range sessionTables {
		if err := s.importTable(zr, t, id, m); err != nil {
			s.purge(id)
			return 0, fmt.Errorf("%s: %w", t, err)
		}
	}
	if err := s.importTable(zr, "session", id, m); err != nil {
		s.purge(id)
		return 0, fmt.Errorf("session: %w", err)
	}
	return id, nil
}

// importBatch is the number of rows per transaction.
const importBatch = 5000

// importTable inserts the rows of one table file for session id. Columns
// unknown to this database version are skipped.
func (s *Store) importTable(zr *zip.Reader, table string, id int64, m Manifest) error {
	known := map[string]bool{}
	rows, err := s.ro.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		known[n] = true
	}
	rows.Close()

	f, err := zr.Open(table + ".jsonl")
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(bufio.NewReader(f))
	dec.UseNumber() // nanosecond timestamps exceed float64 precision
	var cols []string
	if err := dec.Decode(&cols); err != nil {
		return err
	}
	var keep []int
	var names []string
	for i, c := range cols {
		if known[c] {
			keep = append(keep, i)
			names = append(names, c)
		}
	}
	query := `INSERT INTO ` + table + `(` + strings.Join(names, ",") + `) VALUES(` + strings.TrimSuffix(strings.Repeat("?,", len(names)), ",") + `)`
	total := 0
	for done := false; !done; {
		batch := [][]any{}
		for len(batch) < importBatch {
			var vals []any
			if err := dec.Decode(&vals); err == io.EOF {
				done = true
				break
			} else if err != nil {
				return err
			}
			if len(vals) != len(cols) {
				return fmt.Errorf("Zeile mit %d statt %d Werten", len(vals), len(cols))
			}
			args := make([]any, len(keep))
			for j, i := range keep {
				args[j] = s.importValue(table, cols[i], vals[i], id, m)
			}
			batch = append(batch, args)
		}
		total += len(batch)
		if err := s.insertBatch(query, table, batch, id); err != nil {
			return err
		}
	}
	if table == "session" && total != 1 {
		return fmt.Errorf("%d statt 1 Messung in der Datei", total)
	}
	return nil
}

func (s *Store) importValue(table, col string, v any, id int64, m Manifest) any {
	if n, ok := v.(json.Number); ok {
		if x, err := n.Int64(); err == nil {
			v = x
		} else if f, err := n.Float64(); err == nil {
			v = f
		}
	}
	switch {
	case col == "session_id", table == "session" && col == "id":
		return id
	case table == "event" && col == "id":
		return s.lastEvent.Add(1)
	case table == "incident" && col == "id":
		return s.lastIncid.Add(1)
	case table == "session" && col == "note":
		note := fmt.Sprintf("Importiert am %s aus %s (ursprüngliche Messung #%d)", time.Now().Format("02.01.2006 15:04"), m.App, m.Session.ID)
		if t, _ := v.(string); t != "" {
			note = t + "\n" + note
		}
		return note
	}
	return v
}

func (s *Store) insertBatch(query, table string, batch [][]any, id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(query)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, args := range batch {
		if _, err := stmt.Exec(args...); err != nil {
			return err
		}
	}
	if table == "session" {
		// Exported while it was running: ends with its last sample.
		var start int64
		err := tx.QueryRow(`SELECT started_ns FROM session WHERE id=? AND ended_ns IS NULL`, id).Scan(&start)
		if err == nil {
			_, err = closeAt(tx, id, start)
		}
		if err != nil && err != sql.ErrNoRows {
			return err
		}
	}
	return tx.Commit()
}
