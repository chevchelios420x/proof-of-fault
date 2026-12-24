// Package store persists measurement sessions in an embedded SQLite database
// (WAL mode, pure Go driver: no CGO required).
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/chevchelios420x/proof-of-fault/internal/config"
)

const schema = `
CREATE TABLE IF NOT EXISTS session (
	id         INTEGER PRIMARY KEY,
	target     TEXT NOT NULL,
	target_ip  TEXT NOT NULL,
	started_ns INTEGER NOT NULL,
	ended_ns   INTEGER,
	host_info  TEXT
);
CREATE TABLE IF NOT EXISTS path_snapshot (
	session_id INTEGER NOT NULL,
	ts_ns      INTEGER NOT NULL,
	hops       TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sample (
	session_id INTEGER NOT NULL,
	zone       TEXT NOT NULL,
	ts_ns      INTEGER NOT NULL,
	rtt_us     INTEGER            -- NULL = loss
);
CREATE INDEX IF NOT EXISTS sample_idx ON sample(session_id, zone, ts_ns);
CREATE TABLE IF NOT EXISTS hop_zone (
	addr TEXT PRIMARY KEY,
	zone TEXT NOT NULL            -- user override, remembered across sessions
);
CREATE TABLE IF NOT EXISTS hop_pref (
	addr    TEXT PRIMARY KEY,
	name    TEXT NOT NULL DEFAULT '', -- optional user label
	watched INTEGER NOT NULL DEFAULT 0 -- own line in the live chart
);
CREATE TABLE IF NOT EXISTS event (
	id         INTEGER PRIMARY KEY,
	session_id INTEGER NOT NULL,
	ts_ns      INTEGER NOT NULL,
	end_ns     INTEGER NOT NULL DEFAULT 0,
	kind       TEXT NOT NULL,     -- session | path | path_change | zones | loss | loss_hop | spike | outage_start | outage_end
	severity   TEXT NOT NULL,     -- info | ok | warn | crit
	zone       TEXT NOT NULL DEFAULT '',
	ttl        INTEGER NOT NULL DEFAULT 0,
	addr       TEXT NOT NULL DEFAULT '',
	title      TEXT NOT NULL,
	detail     TEXT NOT NULL DEFAULT '',
	count      INTEGER NOT NULL DEFAULT 0,
	value_ms   REAL NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS event_idx ON event(session_id, ts_ns);
CREATE TABLE IF NOT EXISTS custom_point (
	host    TEXT PRIMARY KEY,       -- IP or host name entered by the user
	name    TEXT NOT NULL DEFAULT '',
	zone    TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS incident (
	id         INTEGER PRIMARY KEY,
	session_id INTEGER NOT NULL,
	start_ns   INTEGER NOT NULL,
	end_ns     INTEGER NOT NULL,
	class      TEXT NOT NULL,
	data       TEXT NOT NULL      -- JSON: Incident
);
CREATE INDEX IF NOT EXISTS incident_idx ON incident(session_id, start_ns);
CREATE TABLE IF NOT EXISTS setting (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS docsis_snapshot (
	session_id INTEGER NOT NULL,
	ts_ns      INTEGER NOT NULL,
	reason     TEXT NOT NULL,
	status     TEXT NOT NULL,
	data       TEXT NOT NULL      -- JSON: docsis.Snapshot
);
CREATE INDEX IF NOT EXISTS docsis_idx ON docsis_snapshot(session_id, ts_ns);
CREATE TABLE IF NOT EXISTS outage (
	session_id INTEGER NOT NULL,
	zone       TEXT NOT NULL,     -- zone the fault is attributed to
	start_ns   INTEGER NOT NULL,
	end_ns     INTEGER            -- NULL = still ongoing
);
`

// Sample is one probe result. RTT < 0 means loss.
type Sample struct {
	SessionID int64
	Zone      string
	At        time.Time
	RTT       time.Duration
}

// Store wraps the database. All writes go through one connection; reports
// and lists use separate read-only connections, so that a long evaluation
// never delays the running measurement (WAL allows both at once).
type Store struct {
	db *sql.DB // writer (one connection)
	ro *sql.DB // readers

	mu       sync.Mutex
	pending  []op
	writeErr error // last write problem, nil once writing works again
	dropped  int

	flushMu              sync.Mutex
	lastEvent, lastIncid atomic.Int64 // highest IDs handed out
	stop                 chan struct{}
	wg                   sync.WaitGroup
}

// DefaultPath returns %AppData%\proof-of-fault\data.db (or the OS equivalent).
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "proof-of-fault")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(dir, "data.db"), nil
}

// Open opens (or creates) the database at path. Only one process may use it
// at a time: measurements still marked as running are closed, because their
// process must have ended unexpectedly.
func Open(path string) (*Store, error) {
	uri := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", uri+"&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(67108864)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// Migrations for databases of older versions (errors = column exists).
	db.Exec(`ALTER TABLE custom_point ADD COLUMN tcp INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE custom_point ADD COLUMN port INTEGER NOT NULL DEFAULT 443`)
	db.Exec(`ALTER TABLE session ADD COLUMN note TEXT NOT NULL DEFAULT ''`)
	db.Exec(`ALTER TABLE session ADD COLUMN netinfo TEXT NOT NULL DEFAULT ''`)
	seedCustomPoints(db)
	ro, err := sql.Open("sqlite", uri+"&_pragma=query_only(1)")
	if err != nil {
		db.Close()
		return nil, err
	}
	ro.SetMaxOpenConns(6)
	ro.SetMaxIdleConns(2)
	s := &Store{db: db, ro: ro, stop: make(chan struct{})}
	for table, c := range map[string]*atomic.Int64{"event": &s.lastEvent, "incident": &s.lastIncid} {
		var n int64
		if err := db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM ` + table).Scan(&n); err != nil {
			ro.Close()
			db.Close()
			return nil, err
		}
		c.Store(n)
	}
	if err := s.closeAborted(); err != nil {
		ro.Close()
		db.Close()
		return nil, err
	}
	s.wg.Add(2)
	go s.flushLoop()
	go func() { defer s.wg.Done(); s.purgeOrphans() }()
	return s, nil
}

// Close flushes pending data and closes the database.
func (s *Store) Close() error {
	close(s.stop)
	s.wg.Wait()
	s.ro.Close()
	return s.db.Close()
}

// CreateSession starts a new session at the given time. IDs are never reused,
// not even after the newest session was deleted: reports and exports refer
// to them.
func (s *Store) CreateSession(target, ip string, hostInfo any, at time.Time) (int64, error) {
	hi, _ := json.Marshal(hostInfo)
	id, err := s.newSessionID()
	if err != nil {
		return 0, err
	}
	_, err = s.db.Exec(`INSERT INTO session(id, target, target_ip, started_ns, host_info) VALUES(?,?,?,?,?)`,
		id, target, ip, at.UnixNano(), string(hi))
	return id, err
}

func (s *Store) newSessionID() (int64, error) {
	var id int64
	err := s.db.QueryRow(`INSERT INTO setting(key, value) VALUES('last_session',
		1 + (SELECT MAX(COALESCE((SELECT MAX(id) FROM session),0), COALESCE((SELECT MAX(session_id) FROM sample),0), COALESCE((SELECT MAX(session_id) FROM event),0))))
		ON CONFLICT(key) DO UPDATE SET value = MAX(CAST(value AS INTEGER) + 1, CAST(excluded.value AS INTEGER))
		RETURNING CAST(value AS INTEGER)`).Scan(&id)
	return id, err
}

// EndSession marks a session as finished at the given time and closes open
// outages.
func (s *Store) EndSession(id int64, at time.Time) {
	now := at.UnixNano()
	s.enqueue(op{q: `UPDATE outage SET end_ns=? WHERE session_id=? AND end_ns IS NULL`, args: []any{now, id}})
	s.enqueue(op{q: `UPDATE session SET ended_ns=? WHERE id=?`, args: []any{now, id}})
	s.flush()
}

// SavePath stores a snapshot of the discovered path (JSON).
func (s *Store) SavePath(id int64, at time.Time, hops any) error {
	b, err := json.Marshal(hops)
	if err != nil {
		return err
	}
	s.enqueue(op{q: `INSERT INTO path_snapshot(session_id, ts_ns, hops) VALUES(?,?,?)`, args: []any{id, at.UnixNano(), string(b)}})
	return nil
}

// StartOutage records the beginning of an outage attributed to zone.
func (s *Store) StartOutage(id int64, zone string, at time.Time) {
	s.enqueue(op{q: `INSERT INTO outage(session_id, zone, start_ns) VALUES(?,?,?)`, args: []any{id, zone, at.UnixNano()}})
}

// EndOutage closes the open outage of zone.
func (s *Store) EndOutage(id int64, zone string, at time.Time) {
	s.enqueue(op{q: `UPDATE outage SET end_ns=? WHERE session_id=? AND zone=? AND end_ns IS NULL`, args: []any{at.UnixNano(), id, zone}})
}

// SessionInfo describes a stored session.
type SessionInfo struct {
	ID        int64  `json:"id"`
	Target    string `json:"target"`
	TargetIP  string `json:"targetIp"`
	StartedAt int64  `json:"startedAt"` // unix ms
	EndedAt   int64  `json:"endedAt"`   // unix ms, 0 = running/aborted
	HostInfo  string `json:"hostInfo"`
	Note      string `json:"note"` // user comment, e.g. to compare measurements
	// NetInfo is the network snapshot (JSON of netinfo.Snapshot) taken at
	// the start of the measurement; "" if none.
	NetInfo json.RawMessage `json:"netInfo,omitempty"`
}

// SetNetInfo stores the network snapshot of a session (any JSON value).
func (s *Store) SetNetInfo(id int64, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE session SET netinfo=? WHERE id=?`, string(b), id)
	return err
}

// SetSessionNote stores the user comment of a session.
func (s *Store) SetSessionNote(id int64, note string) error {
	_, err := s.db.Exec(`UPDATE session SET note=? WHERE id=?`, note, id)
	return err
}

const sessionCols = `id, target, target_ip, started_ns, COALESCE(ended_ns,0), COALESCE(host_info,''), COALESCE(note,'')`

func scanSession(scan func(...any) error, x *SessionInfo, more ...any) error {
	var st, en int64
	err := scan(append([]any{&x.ID, &x.Target, &x.TargetIP, &st, &en, &x.HostInfo, &x.Note}, more...)...)
	x.StartedAt, x.EndedAt = st/1e6, en/1e6
	return err
}

// Sessions lists sessions, newest first (without the network snapshot).
func (s *Store) Sessions() ([]SessionInfo, error) {
	rows, err := s.ro.Query(`SELECT ` + sessionCols + ` FROM session ORDER BY started_ns DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionInfo
	for rows.Next() {
		var x SessionInfo
		if err := scanSession(rows.Scan, &x); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Session returns one session.
func (s *Store) Session(id int64) (SessionInfo, error) {
	var x SessionInfo
	var ni string
	err := scanSession(s.ro.QueryRow(`SELECT `+sessionCols+`, COALESCE(netinfo,'') FROM session WHERE id=?`, id).Scan, &x, &ni)
	if err == sql.ErrNoRows {
		return x, fmt.Errorf("Messung #%d nicht gefunden", id)
	}
	if ni != "" {
		x.NetInfo = json.RawMessage(ni)
	}
	return x, err
}

// Outage is a stored outage.
type Outage struct {
	Zone    string  `json:"zone"`
	Start   int64   `json:"start"` // unix ms
	End     int64   `json:"end"`   // unix ms, 0 = ongoing
	Seconds float64 `json:"seconds"`
}

// Outages returns the outages of a session.
func (s *Store) Outages(id int64) ([]Outage, error) {
	s.flush()
	rows, err := s.ro.Query(`SELECT zone, start_ns, COALESCE(end_ns,0) FROM outage WHERE session_id=? ORDER BY start_ns`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outage
	for rows.Next() {
		var o Outage
		var st, en int64
		if err := rows.Scan(&o.Zone, &st, &en); err != nil {
			return nil, err
		}
		o.Start, o.End = st/1e6, en/1e6
		end := en
		if end == 0 {
			end = time.Now().UnixNano()
		}
		o.Seconds = float64(end-st) / 1e9
		out = append(out, o)
	}
	return out, rows.Err()
}

// LatestPath returns the most recent path snapshot as raw JSON.
func (s *Store) LatestPath(id int64) (string, error) {
	s.flush()
	var hops string
	err := s.ro.QueryRow(`SELECT hops FROM path_snapshot WHERE session_id=? ORDER BY ts_ns DESC LIMIT 1`, id).Scan(&hops)
	if err == sql.ErrNoRows {
		return "[]", nil
	}
	return hops, err
}

// PathChanges returns the number of stored path snapshots minus one.
func (s *Store) PathChanges(id int64) (int, error) {
	s.flush()
	var n int
	err := s.ro.QueryRow(`SELECT COUNT(*) FROM path_snapshot WHERE session_id=?`, id).Scan(&n)
	if n > 0 {
		n--
	}
	return n, err
}

// HopZones returns the user's zone overrides by hop address.
func (s *Store) HopZones() (map[string]string, error) {
	rows, err := s.ro.Query(`SELECT addr, zone FROM hop_zone`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var a, z string
		if err := rows.Scan(&a, &z); err != nil {
			return nil, err
		}
		out[a] = z
	}
	return out, rows.Err()
}

// SetHopZone remembers a zone override; an empty zone removes it.
func (s *Store) SetHopZone(addr, zone string) error {
	if zone == "" {
		_, err := s.db.Exec(`DELETE FROM hop_zone WHERE addr=?`, addr)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO hop_zone(addr, zone) VALUES(?,?) ON CONFLICT(addr) DO UPDATE SET zone=excluded.zone`, addr, zone)
	return err
}

// HopPref holds per-hop user preferences.
type HopPref struct {
	Name    string
	Watched bool
}

// HopPrefs returns the stored per-hop preferences by address.
func (s *Store) HopPrefs() (map[string]HopPref, error) {
	rows, err := s.ro.Query(`SELECT addr, name, watched FROM hop_pref`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]HopPref{}
	for rows.Next() {
		var a string
		var p HopPref
		if err := rows.Scan(&a, &p.Name, &p.Watched); err != nil {
			return nil, err
		}
		out[a] = p
	}
	return out, rows.Err()
}

// HopNames returns the user labels by hop address.
func (s *Store) HopNames() map[string]string {
	prefs, _ := s.HopPrefs()
	out := map[string]string{}
	for a, p := range prefs {
		if p.Name != "" {
			out[a] = p.Name
		}
	}
	return out
}

// SetHopName stores a label for a hop ("" removes it).
func (s *Store) SetHopName(addr, name string) error {
	_, err := s.db.Exec(`INSERT INTO hop_pref(addr, name) VALUES(?,?) ON CONFLICT(addr) DO UPDATE SET name=excluded.name`, addr, name)
	return err
}

// SetHopWatched stores whether a hop gets its own chart line.
func (s *Store) SetHopWatched(addr string, on bool) error {
	_, err := s.db.Exec(`INSERT INTO hop_pref(addr, watched) VALUES(?,?) ON CONFLICT(addr) DO UPDATE SET watched=excluded.watched`, addr, on)
	return err
}

// Event is one entry of the session's event log.
type Event struct {
	ID       int64   `json:"id"`
	T        int64   `json:"t"`   // unix ms
	End      int64   `json:"end"` // unix ms, 0 = point in time
	Kind     string  `json:"kind"`
	Severity string  `json:"severity"`
	Zone     string  `json:"zone"` // zone the event is attributed to
	TTL      int     `json:"ttl"`  // hop from which on the event was observed
	Addr     string  `json:"addr"`
	Title    string  `json:"title"`
	Detail   string  `json:"detail"`
	Count    int     `json:"count"`   // affected seconds / probes
	ValueMs  float64 `json:"valueMs"` // e.g. peak RTT of a spike
}

// AddEvent stores an event and returns it with its ID.
func (s *Store) AddEvent(sid int64, e Event) Event {
	e.ID = s.lastEvent.Add(1)
	s.enqueue(op{q: `INSERT INTO event(id, session_id, ts_ns, end_ns, kind, severity, zone, ttl, addr, title, detail, count, value_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, args: []any{e.ID, sid, e.T * 1e6, e.End * 1e6, e.Kind, e.Severity, e.Zone, e.TTL, e.Addr, e.Title, e.Detail, e.Count, e.ValueMs}})
	return e
}

// Events returns the event log of a session in time order.
func (s *Store) Events(sid int64) ([]Event, error) {
	s.flush()
	rows, err := s.ro.Query(`SELECT id, ts_ns, end_ns, kind, severity, zone, ttl, addr, title, detail, count, value_ms
		FROM event WHERE session_id=? ORDER BY ts_ns, id`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var t, end int64
		if err := rows.Scan(&e.ID, &t, &end, &e.Kind, &e.Severity, &e.Zone, &e.TTL, &e.Addr, &e.Title, &e.Detail, &e.Count, &e.ValueMs); err != nil {
			return nil, err
		}
		e.T, e.End = t/1e6, end/1e6
		out = append(out, e)
	}
	return out, rows.Err()
}

// CustomPoint is a user-defined extra measuring point (e.g. a LAN device).
type CustomPoint struct {
	Host    string `json:"host"`
	Name    string `json:"name"`
	Zone    string `json:"zone"`
	Enabled bool   `json:"enabled"`
	TCP     bool   `json:"tcp"`  // additionally check a TCP connect every second
	Port    int    `json:"port"` // TCP port (default 443)
}

// CustomPoints returns all user-defined measuring points.
func (s *Store) CustomPoints() ([]CustomPoint, error) {
	rows, err := s.ro.Query(`SELECT host, name, zone, enabled, tcp, port FROM custom_point ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomPoint
	for rows.Next() {
		var p CustomPoint
		if err := rows.Scan(&p.Host, &p.Name, &p.Zone, &p.Enabled, &p.TCP, &p.Port); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SaveCustomPoint inserts or updates a measuring point.
func (s *Store) SaveCustomPoint(p CustomPoint) error {
	if p.Port <= 0 || p.Port > 65535 {
		p.Port = 443
	}
	_, err := s.db.Exec(`INSERT INTO custom_point(host, name, zone, enabled, tcp, port) VALUES(?,?,?,?,?,?)
		ON CONFLICT(host) DO UPDATE SET name=excluded.name, zone=excluded.zone, enabled=excluded.enabled, tcp=excluded.tcp, port=excluded.port`,
		p.Host, p.Name, p.Zone, p.Enabled, p.TCP, p.Port)
	return err
}

// DeleteCustomPoint removes a measuring point.
func (s *Store) DeleteCustomPoint(host string) error {
	_, err := s.db.Exec(`DELETE FROM custom_point WHERE host=?`, host)
	return err
}

// IncidentSeries is one row of an incident matrix.
type IncidentSeries struct {
	Key    string    `json:"key"`
	Label  string    `json:"label"`
	Zone   string    `json:"zone"`
	Custom bool      `json:"custom"` // user-defined measuring point
	Target bool      `json:"target"` // main target
	States string    `json:"states"` // per second: '.' ok, 's' slow, 'x' no answer, 'p' maybe false positive, '-' not probed
	RTT    []float64 `json:"rtt"`    // per second in ms, -1 = no answer / not probed
	Lost   int       `json:"lost"`   // lost seconds within the problem period
	Maybe  int       `json:"maybe"`  // seconds "maybe false positive" (other protocol answered)
}

// Incident is one disruption with the state of every measuring point per
// second, including a few seconds before and after.
type Incident struct {
	ID       int64            `json:"id"`
	T        int64            `json:"t"`   // start of the problem (unix ms)
	End      int64            `json:"end"` // end of the problem (unix ms)
	Seconds  int              `json:"seconds"`
	Class    string           `json:"class"` // lan | isp | isp_core | target | alt | device
	Title    string           `json:"title"`
	Detail   string           `json:"detail"`
	Origin   string           `json:"origin"` // first failing point on the path
	Columns  []int64          `json:"columns"`
	PreRoll  int              `json:"preRoll"`  // columns before the problem
	PostRoll int              `json:"postRoll"` // columns after the problem
	Series   []IncidentSeries `json:"series"`
	Classes  map[string]int   `json:"classes"` // seconds per class within the incident
}

// AddIncident stores an incident.
func (s *Store) AddIncident(sid int64, in Incident) Incident {
	b, _ := json.Marshal(in)
	in.ID = s.lastIncid.Add(1)
	s.enqueue(op{q: `INSERT INTO incident(id, session_id, start_ns, end_ns, class, data) VALUES(?,?,?,?,?,?)`,
		args: []any{in.ID, sid, in.T * 1e6, in.End * 1e6, in.Class, string(b)}})
	return in
}

// Incidents returns the incidents of a session in time order.
func (s *Store) Incidents(sid int64) ([]Incident, error) {
	s.flush()
	rows, err := s.ro.Query(`SELECT id, data FROM incident WHERE session_id=? ORDER BY start_ns`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Incident
	for rows.Next() {
		var id int64
		var data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		var in Incident
		if err := json.Unmarshal([]byte(data), &in); err != nil {
			continue
		}
		in.ID = id
		out = append(out, in)
	}
	return out, rows.Err()
}

// Settings returns the stored settings (defaults for missing values).
func (s *Store) Settings() config.Settings {
	var raw string
	cfg := config.Defaults()
	if err := s.ro.QueryRow(`SELECT value FROM setting WHERE key='settings'`).Scan(&raw); err == nil {
		json.Unmarshal([]byte(raw), &cfg)
	}
	return cfg.Normalize()
}

// SaveSettings stores the settings.
func (s *Store) SaveSettings(cfg config.Settings) error {
	b, err := json.Marshal(cfg.Normalize())
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO setting(key, value) VALUES('settings', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(b))
	return err
}

// DefaultCustomPoints are suggested once as backup targets (switched off, so
// nothing is measured until the user enables them).
var DefaultCustomPoints = []CustomPoint{
	{Host: "1.1.1.1", Name: "Cloudflare DNS", Zone: "WAN", Port: 443},
	{Host: "9.9.9.9", Name: "Quad9 DNS", Zone: "WAN", Port: 443},
	{Host: "8.8.8.8", Name: "Google DNS", Zone: "WAN", Port: 443},
}

// seedCustomPoints adds the suggestions exactly once per database; entries
// the user deleted do not come back.
func seedCustomPoints(db *sql.DB) {
	var done string
	if db.QueryRow(`SELECT value FROM setting WHERE key='seeded_custom'`).Scan(&done) == nil {
		return
	}
	for _, p := range DefaultCustomPoints {
		db.Exec(`INSERT OR IGNORE INTO custom_point(host, name, zone, enabled, tcp, port) VALUES(?,?,?,0,0,?)`, p.Host, p.Name, p.Zone, p.Port)
	}
	db.Exec(`INSERT INTO setting(key, value) VALUES('seeded_custom', '1')`)
}

// AddDocsis stores a DOCSIS reading (v must marshal to JSON with a "t" field).
func (s *Store) AddDocsis(sid int64, t time.Time, reason, status string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.enqueue(op{q: `INSERT INTO docsis_snapshot(session_id, ts_ns, reason, status, data) VALUES(?,?,?,?,?)`,
		args: []any{sid, t.UnixNano(), reason, status, string(b)}})
	return nil
}

// DocsisSnapshots returns the raw JSON of all DOCSIS readings of a session.
func (s *Store) DocsisSnapshots(sid int64) ([]json.RawMessage, error) {
	s.flush()
	rows, err := s.ro.Query(`SELECT data FROM docsis_snapshot WHERE session_id=? ORDER BY ts_ns`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(d))
	}
	return out, rows.Err()
}
