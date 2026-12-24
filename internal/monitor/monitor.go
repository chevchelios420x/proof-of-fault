// Package monitor runs a measurement session: path discovery, one probe per
// zone and second, fault attribution and persistence.
package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chevchelios420x/proof-of-fault/internal/config"
	"github.com/chevchelios420x/proof-of-fault/internal/docsis"
	"github.com/chevchelios420x/proof-of-fault/internal/metrics"
	"github.com/chevchelios420x/proof-of-fault/internal/netinfo"
	"github.com/chevchelios420x/proof-of-fault/internal/path"
	"github.com/chevchelios420x/proof-of-fault/internal/power"
	"github.com/chevchelios420x/proof-of-fault/internal/probe"
	"github.com/chevchelios420x/proof-of-fault/internal/secret"
	"github.com/chevchelios420x/proof-of-fault/internal/store"
)

const (
	interval = time.Second
)

// Emitter delivers events to the UI.
type Emitter func(event string, data any)

// Event names.
const (
	EvStatus  = "status"
	EvPath    = "path"
	EvSamples = "samples"
	EvStats   = "stats"
	EvOutage  = "outage"
)

// Status is sent whenever the state of the monitor changes.
type Status struct {
	State     string                `json:"state"` // idle | resolving | discovering | waiting | running | error
	Message   string                `json:"message"`
	Warning   string                `json:"warning"` // problem while running, e.g. samples cannot be stored
	SessionID int64                 `json:"sessionId"`
	Continues int64                 `json:"continues"` // previous session of the same measurement (daily split), 0 = none
	StartedAt int64                 `json:"startedAt"` // start of the whole measurement (unix ms)
	Outage    *OutageEvent          `json:"outage"`    // running outage, for browsers that connect meanwhile
	Target    string                `json:"target"`
	TargetIP  string                `json:"targetIp"`
	Reps      []path.Representative `json:"reps"`
	Hops      []path.Hop            `json:"hops"`
	Watched   []string              `json:"watched"` // hop addresses probed individually
	Names     map[string]string     `json:"names"`   // user labels by hop address
	Custom    []CustomStatus        `json:"custom"`  // user-defined measuring points
}

// HopKey is the series key used for individually watched hops.
func HopKey(addr string) string { return "hop:" + addr }

// DevKey is the series key of a user-defined measuring point.
func DevKey(host string) string { return "dev:" + host }

// TCPKey is the series key of the TCP check of a user-defined point.
func TCPKey(host string) string { return "tcp:" + host }

// isExtraKey reports whether a series key belongs to a user-defined point
// (ICMP or TCP) or a watched hop, i.e. not to a zone measuring point.
func isExtraKey(k string) bool {
	return strings.HasPrefix(k, "hop:") || strings.HasPrefix(k, "dev:") || strings.HasPrefix(k, "tcp:")
}

// CustomStatus is a user-defined measuring point as shown in the UI.
type CustomStatus struct {
	store.CustomPoint
	IP    string `json:"ip"`    // resolved address ("" = not resolved)
	Error string `json:"error"` // resolution problem
}

// LiveSample is sent to the UI in batches once per second.
type LiveSample struct {
	Zone  string  `json:"zone"`  // zone or HopKey(addr)
	T     int64   `json:"t"`     // unix ms
	RTTMs float64 `json:"rttMs"` // -1 = loss
}

// OutageEvent is sent when the attributed fault zone changes.
type OutageEvent struct {
	Zone   path.Zone `json:"zone"` // empty = recovered
	Since  int64     `json:"since"`
	Active bool      `json:"active"`
}

// Monitor owns at most one running session.
type Monitor struct {
	prober probe.Prober
	store  *store.Store
	emit   Emitter

	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	cmds    chan func(*runner)
	looping bool // the session loop accepts cmds
	status  Status
	watched map[string]bool
	cfg     config.Settings
}

// Settings returns the current settings.
func (m *Monitor) Settings() config.Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// SaveSettings stores new settings and applies them immediately (also to a
// running measurement).
func (m *Monitor) SaveSettings(cfg config.Settings) error {
	cfg = cfg.Normalize()
	// Password: new value → store protected; empty + HasPassword → keep the
	// stored one; empty without HasPassword → remove it.
	switch {
	case cfg.Fritz.Password != "":
		cfg.Fritz.Password = secret.Protect(cfg.Fritz.Password)
	case cfg.Fritz.HasPassword:
		cfg.Fritz.Password = m.Settings().Fritz.Password
	}
	cfg.Fritz.HasPassword = cfg.Fritz.Password != ""
	if err := m.store.SaveSettings(cfg); err != nil {
		return err
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
	custom := m.Status().Custom
	m.send(func(r *runner) {
		r.cfg = cfg
		r.setCustom(custom) // zone roles may have changed
	})
	return nil
}

// New creates a monitor.
func New(p probe.Prober, s *store.Store, emit Emitter) *Monitor {
	m := &Monitor{prober: p, store: s, emit: emit, watched: map[string]bool{}, cfg: s.Settings()}
	prefs, _ := s.HopPrefs()
	for a, p := range prefs {
		if p.Watched {
			m.watched[a] = true
		}
	}
	m.status = Status{State: "idle", Watched: m.watchedList(), Names: s.HopNames()}
	go m.applyCustom() // resolving host names must not delay the start
	return m
}

// Status returns the current status.
func (m *Monitor) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Monitor) setStatus(f func(*Status)) {
	m.mu.Lock()
	f(&m.status)
	st := m.status
	m.mu.Unlock()
	m.emit(EvStatus, st)
}

// Start begins monitoring target (IP or host name).
func (m *Monitor) Start(target string) error { return m.start(target, false) }

// Resume continues a measurement after a restart of the service. Unlike
// Start it does not give up: right after booting the network may be missing,
// and during an outage neither DNS nor traceroute work.
func (m *Monitor) Resume(target string) error { return m.start(target, true) }

func (m *Monitor) start(target string, resume bool) error {
	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return errors.New("Überwachung läuft bereits")
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.done = make(chan struct{})
	m.cmds = make(chan func(*runner), 16)
	m.status = Status{State: "resolving", Target: target, Watched: m.watchedList(), Names: m.store.HopNames(), Custom: m.status.Custom}
	m.mu.Unlock()

	go func() {
		defer close(m.done)
		err := m.run(ctx, target, resume)
		m.mu.Lock()
		m.looping = false
		m.mu.Unlock()
		if err != nil && !errors.Is(err, context.Canceled) {
			m.setStatus(func(s *Status) { s.State, s.Message, s.Warning = "error", err.Error(), "" })
		} else {
			m.setStatus(func(s *Status) { s.State, s.Message, s.Warning = "idle", "", "" })
		}
		m.mu.Lock()
		m.cancel = nil
		m.mu.Unlock()
	}()
	return nil
}

// send runs f inside the session loop; it reports false if no session runs.
func (m *Monitor) send(f func(*runner)) bool {
	m.mu.Lock()
	cmds, done, running := m.cmds, m.done, m.cancel != nil && m.looping
	m.mu.Unlock()
	if !running {
		return false
	}
	select {
	case cmds <- f:
		return true
	case <-done:
		return false
	}
}

func (m *Monitor) watchedList() []string {
	out := make([]string, 0, len(m.watched))
	for a := range m.watched {
		out = append(out, a)
	}
	return out
}

func (m *Monitor) overrides() map[string]path.Zone {
	raw, _ := m.store.HopZones()
	out := make(map[string]path.Zone, len(raw))
	for a, z := range raw {
		out[a] = path.Zone(z)
	}
	return out
}

// SetHopWatched adds or removes a hop from individual probing (chart line).
func (m *Monitor) SetHopWatched(addr string, on bool) {
	m.store.SetHopWatched(addr, on)
	m.mu.Lock()
	if on {
		m.watched[addr] = true
	} else {
		delete(m.watched, addr)
	}
	m.status.Watched = m.watchedList()
	m.mu.Unlock()
	m.send(func(r *runner) { r.syncWatched() })
	m.setStatus(func(*Status) {})
}

// customStatus resolves all user-defined measuring points.
func (m *Monitor) customStatus(ctx context.Context) []CustomStatus {
	pts, _ := m.store.CustomPoints()
	known := map[string]string{}
	for _, c := range m.Status().Custom {
		known[c.Host] = c.IP
	}
	out := make([]CustomStatus, 0, len(pts))
	for _, p := range pts {
		cs := CustomStatus{CustomPoint: p}
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		a, err := resolve(rctx, p.Host)
		cancel()
		if err != nil {
			cs.Error = err.Error()
			cs.IP = known[p.Host] // no DNS during an outage: keep measuring
		} else {
			cs.IP = a.String()
		}
		out = append(out, cs)
	}
	return out
}

// SaveCustomPoint adds or updates a user-defined measuring point. An empty
// zone is derived from the address (private → LAN, otherwise WAN).
func (m *Monitor) SaveCustomPoint(p store.CustomPoint) error {
	p.Host = strings.TrimSpace(p.Host)
	p.Name = strings.TrimSpace(p.Name)
	if p.Host == "" {
		return errors.New("bitte IP-Adresse oder Hostnamen angeben")
	}
	if p.Zone != "" && m.Settings().Role(p.Zone) == "" {
		return fmt.Errorf("ungültige Zone %q", p.Zone)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	a, err := resolve(ctx, p.Host)
	cancel()
	if err != nil {
		return err
	}
	if p.Zone == "" {
		p.Zone = string(path.WAN)
		if a.IsPrivate() || a.IsLinkLocalUnicast() {
			p.Zone = string(path.LAN)
		}
	}
	if err := m.store.SaveCustomPoint(p); err != nil {
		return err
	}
	m.applyCustom()
	return nil
}

// AddSuggestedPoints adds the suggested backup targets (1.1.1.1, 9.9.9.9,
// 8.8.8.8) that are not in the list yet, switched off.
func (m *Monitor) AddSuggestedPoints() error {
	have := map[string]bool{}
	pts, _ := m.store.CustomPoints()
	for _, p := range pts {
		have[p.Host] = true
	}
	for _, p := range store.DefaultCustomPoints {
		if !have[p.Host] {
			if err := m.store.SaveCustomPoint(p); err != nil {
				return err
			}
		}
	}
	m.applyCustom()
	return nil
}

// DeleteCustomPoint removes a user-defined measuring point.
func (m *Monitor) DeleteCustomPoint(host string) error {
	if err := m.store.DeleteCustomPoint(host); err != nil {
		return err
	}
	m.applyCustom()
	return nil
}

func (m *Monitor) applyCustom() {
	cs := m.customStatus(context.Background())
	m.send(func(r *runner) { r.setCustom(cs) })
	m.setStatus(func(s *Status) { s.Custom = cs })
}

// SetHopName stores a user label for a hop ("" removes it).
func (m *Monitor) SetHopName(addr, name string) error {
	if err := m.store.SetHopName(addr, strings.TrimSpace(name)); err != nil {
		return err
	}
	names := m.store.HopNames()
	m.send(func(r *runner) { r.names = names })
	m.setStatus(func(s *Status) { s.Names = names })
	return nil
}

// SetHopZone stores a user zone for a hop address (remembered permanently;
// "" restores automatic classification) and applies it immediately.
func (m *Monitor) SetHopZone(addr string, zone path.Zone) error {
	if zone != "" && !path.ValidZone(zone) {
		return fmt.Errorf("ungültige Zone %q", zone)
	}
	if err := m.store.SetHopZone(addr, string(zone)); err != nil {
		return err
	}
	ov := m.overrides()
	if m.send(func(r *runner) { r.reclassify(ov) }) {
		return nil
	}
	m.setStatus(func(s *Status) {
		hops := append([]path.Hop(nil), s.Hops...)
		path.Classify(hops, ov)
		s.Hops = hops
	})
	return nil
}

// Stop ends the running session and waits for it to finish.
func (m *Monitor) Stop() {
	m.mu.Lock()
	cancel, done := m.cancel, m.done
	m.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func resolve(ctx context.Context, target string) (netip.Addr, error) {
	if a, err := netip.ParseAddr(target); err == nil {
		if !a.Is4() {
			return netip.Addr{}, errors.New("IPv6 wird noch nicht unterstützt")
		}
		return a, nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", target)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("DNS-Auflösung von %q fehlgeschlagen: %w", target, err)
	}
	if len(addrs) == 0 {
		return netip.Addr{}, fmt.Errorf("keine IPv4-Adresse für %q", target)
	}
	return addrs[0].Unmap(), nil
}

const (
	retryEvery   = 5 * time.Second
	lastPathWait = time.Minute // then resume with the last known route
)

func (m *Monitor) run(ctx context.Context, target string, resume bool) error {
	began := time.Now()
	var dst netip.Addr
	var hops []path.Hop
	for {
		var err error
		if dst, hops, err = m.findPath(ctx, target, resume, time.Since(began) >= lastPathWait); err == nil {
			break
		}
		if !resume || ctx.Err() != nil {
			return err
		}
		m.setStatus(func(s *Status) {
			s.State, s.Message = "waiting", "Messung wird fortgesetzt, sobald das Netzwerk bereit ist ("+err.Error()+")"
		})
		select {
		case <-time.After(retryEvery):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	reps := path.Representatives(ctx, m.prober, hops, dst)
	if err := ctx.Err(); err != nil {
		return err
	}

	m.mu.Lock()
	m.cfg.LastTarget = target
	cfg := m.cfg
	m.mu.Unlock()
	m.store.SaveSettings(cfg)
	if cfg.PreventSleep {
		defer power.KeepAwake().Release()
	}
	start := time.Now()
	sid, err := m.newSession(target, dst, hops, start)
	for err != nil {
		if !resume {
			return err
		}
		m.setStatus(func(s *Status) { s.State, s.Message = "waiting", "Messung kann nicht gespeichert werden: "+err.Error() })
		select {
		case <-time.After(retryEvery):
		case <-ctx.Done():
			return ctx.Err()
		}
		start = time.Now()
		sid, err = m.newSession(target, dst, hops, start)
	}
	m.store.SetResume(target)

	m.mu.Lock()
	m.looping = true
	m.mu.Unlock()
	r := newRunner(m, sid, dst, hops, reps)
	r.target, r.started = target, start
	defer func() { m.store.EndSession(r.sid, time.Now()) }()
	r.setCustom(m.Status().Custom)
	m.setStatus(func(s *Status) {
		s.State, s.Message, s.Hops, s.Reps = "running", "", hops, reps
		s.SessionID, s.TargetIP, s.StartedAt = sid, dst.String(), start.UnixMilli()
	})
	r.logEvent(store.Event{Kind: KindSession, Severity: "info",
		Title:  fmt.Sprintf("Messung gestartet: %s (%s)", target, dst),
		Detail: "Route: " + describePath(hops, r.names) + ". Messpunkte: " + repsText(reps) + "."})
	return r.loop(ctx)
}

// findPath resolves the target and traces the route. When resuming, the
// route of the last measurement replaces what cannot be found out during an
// outage; without any answering hop only after some time (useLast), because
// right after booting the network just is not ready yet.
func (m *Monitor) findPath(ctx context.Context, target string, resume, useLast bool) (netip.Addr, []path.Hop, error) {
	var last []path.Hop
	var lastIP netip.Addr
	if resume {
		ip, js := m.store.LastPath(target)
		if a, err := netip.ParseAddr(ip); err == nil && json.Unmarshal([]byte(js), &last) == nil {
			lastIP = a
		}
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	dst, err := resolve(rctx, target)
	cancel()
	if err != nil {
		if !lastIP.IsValid() {
			return dst, nil, err
		}
		dst = lastIP
	}
	m.setStatus(func(s *Status) {
		s.State, s.TargetIP, s.Message = "discovering", dst.String(), "Ermittle Route (Traceroute) …"
	})
	ov := m.overrides()
	hops, err := path.Discover(ctx, m.prober, dst, ov)
	if err != nil {
		return dst, nil, err
	}
	if len(last) > 0 && dst == lastIP {
		path.Classify(last, ov)
		sameHome := len(hops) > 0 && hops[0].Addr == last[0].Addr
		if len(hops) == 0 && useLast || sameHome && !acceptPath(last, hops, dst) {
			return dst, last, nil
		}
	}
	if len(hops) == 0 {
		return dst, nil, errors.New("kein einziger Hop hat geantwortet – ist die Netzwerkverbindung aktiv?")
	}
	return dst, hops, nil
}

// newSession creates a session with route and network snapshot.
func (m *Monitor) newSession(target string, dst netip.Addr, hops []path.Hop, at time.Time) (int64, error) {
	host, _ := os.Hostname()
	sid, err := m.store.CreateSession(target, dst.String(), map[string]string{
		"hostname": host, "os": runtime.GOOS, "arch": runtime.GOARCH,
	}, at)
	if err != nil {
		return 0, err
	}
	m.store.SavePath(sid, at, hops)
	// Document the measuring computer's network setup (adapter, gateway,
	// routes, ARP) without delaying the measurement.
	go func() { m.store.SetNetInfo(sid, netinfo.Capture(dst)) }()
	return sid, nil
}

// runner holds the state of one running session.
type runner struct {
	m    *Monitor
	sid  int64
	dst  netip.Addr
	hops []path.Hop
	reps []path.Representative

	results    chan result
	zones      map[path.Zone]*zoneState
	hopMode    map[string]*hopProbe // individually watched hops by address
	fault      path.Zone            // currently attributed outage zone, "" = none
	faultSince time.Time
	faultNext  path.Zone // other zone the running outage seems to have moved to
	faultNextN int
	faultNextT time.Time
	pending    []LiveSample
	warning    string

	target   string
	started  time.Time // start of the current session
	alive    time.Time // wall clock of the last activity of the loop
	lastTick time.Time // last judged tick
	settling time.Time // after an interruption: wait for the network until then
	pathGen  int       // discards outdated route evaluations

	// event analysis
	seq         int
	nextSeq     int
	ticks       map[int]*tick
	done        map[int]bool
	base        map[string]*baseline
	episodes    map[string]*episode
	names       map[string]string
	pathUpdates chan []path.Hop
	custom      []customPoint
	recent      []*tickState
	inc         *incBuf
	realLost    map[string]int // losses that reached the target, per series
	persist     map[string]int // consecutive seconds without answer per custom point

	// DOCSIS readings of the cable FRITZ!Box
	fritz         *docsis.Client
	fritzKey      string
	docsisRes     chan docsisResult
	docsisBusy    bool
	docsisPending string
	docsisFailing bool
	lastDocsis    *docsis.Snapshot
	cfg           config.Settings

	ctx context.Context
	wg  *sync.WaitGroup
}

type hopProbe struct {
	ttl    int
	direct bool // answers echo itself; otherwise TTL-limited towards target
}

type result struct {
	seq  int
	zone string // zone or HopKey(addr)
	at   time.Time
	rtt  time.Duration // <0 = loss
}

type zoneState struct {
	stats       metrics.Stats
	streak      int
	streakStart time.Time
}

func newRunner(m *Monitor, sid int64, dst netip.Addr, hops []path.Hop, reps []path.Representative) *runner {
	r := &runner{m: m, sid: sid, dst: dst, hops: hops, reps: reps,
		results: make(chan result, 256), zones: map[path.Zone]*zoneState{}, hopMode: map[string]*hopProbe{},
		seq: 0, nextSeq: 1, ticks: map[int]*tick{}, done: map[int]bool{}, base: map[string]*baseline{},
		episodes: map[string]*episode{}, realLost: map[string]int{}, persist: map[string]int{}, docsisRes: make(chan docsisResult, 1), cfg: m.Settings(), names: m.store.HopNames(), pathUpdates: make(chan []path.Hop, 1)}
	for _, z := range path.Zones {
		r.zones[z] = &zoneState{}
	}
	return r
}

func (r *runner) loop(ctx context.Context) error {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	flush := time.NewTicker(time.Second)
	defer flush.Stop()
	docsisTick := time.NewTicker(time.Duration(r.cfg.Fritz.IntervalSec) * time.Second)
	defer docsisTick.Stop()
	docsisEvery := r.cfg.Fritz.IntervalSec
	rediscoverEvery := time.Duration(r.cfg.RediscoverMin) * time.Minute
	rediscover := time.NewTicker(rediscoverEvery)
	defer rediscover.Stop()
	echoCheck := time.NewTicker(time.Minute)
	defer echoCheck.Stop()

	var wg sync.WaitGroup
	defer wg.Wait()
	r.ctx, r.wg = ctx, &wg
	r.pollDocsis("Messbeginn")
	r.syncWatched()

	r.fire(ctx, &wg)
	for {
		select {
		case <-ctx.Done():
			r.drainTicks(true)
			r.closeFault(r.lastTick.Add(interval))
			r.closeIncident()
			r.closeEpisodes(r.seq, true)
			r.logEvent(store.Event{Kind: KindSession, Severity: "info", Title: "Messung beendet"})
			return ctx.Err()
		case <-tick.C:
			r.checkGap(time.Now())
			r.fire(ctx, &wg)
		case res := <-r.results:
			r.checkGap(time.Now())
			r.handle(res)
		case <-flush.C:
			r.flushLive()
		case <-rediscover.C:
			r.rediscover()
		case <-echoCheck.C:
			r.recheckEcho()
			r.retryCustom()
		case hops := <-r.pathUpdates:
			r.updatePath(hops)
		case f := <-r.m.cmds:
			f(r)
			if r.cfg.Fritz.IntervalSec != docsisEvery { // settings changed
				docsisEvery = r.cfg.Fritz.IntervalSec
				docsisTick.Reset(time.Duration(docsisEvery) * time.Second)
			}
		case <-docsisTick.C:
			r.pollDocsis("Intervall")
		case res := <-r.docsisRes:
			r.handleDocsis(res)
		}
	}
}

// recheckEcho tests again whether measuring points that are measured with
// TTL-limited probes answer a normal ping by now. Routers answer "TTL
// expired" only with low priority and rate-limited, so such probes show
// losses that a normal ping (e.g. Windows ping.exe) does not have. The check
// at route discovery can fail during a disturbance and then stuck for good.
func (r *runner) recheckEcho() {
	for _, rep := range r.reps {
		if rep.Direct || rep.Zone == path.WAN {
			continue
		}
		a, zone := rep.Addr, rep.Zone
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			if !path.AnswersEcho(r.ctx, r.m.prober, a) {
				return
			}
			r.post(func(r *runner) {
				r.reps = slices.Clone(r.reps) // shared with the status
				for i := range r.reps {
					if r.reps[i].Addr == a && r.reps[i].Zone == zone && !r.reps[i].Direct {
						r.reps[i].Direct = true
						r.logEvent(store.Event{Kind: KindPath, Severity: "info", Zone: string(zone),
							Title: "Messpunkt " + a.String() + " wird jetzt direkt angepingt",
							Detail: "Er antwortet auf normale Pings. Bisher wurde er über TTL-begrenzte Pakete gemessen; " +
								"darauf antworten Router oft nur gedrosselt, was als Verlust erscheint."})
					}
				}
			})
		}()
	}
}

// post hands f from a background goroutine to the loop.
func (r *runner) post(f func(*runner)) {
	select {
	case r.m.cmds <- f:
	case <-r.ctx.Done():
	}
}

// retryCustom resolves host names again that failed before (e.g. because
// the service started during an outage).
func (r *runner) retryCustom() {
	for _, c := range r.m.Status().Custom {
		if c.Error != "" && (c.Enabled || c.TCP) {
			go r.m.applyCustom()
			return
		}
	}
}

// gapAfter is how long the loop may be silent (it wakes every second) before
// this counts as interruption: standby, or a frozen computer or VM.
const gapAfter = 5 * time.Second

// checkGap notices interruptions by the wall clock. Nothing was measured
// meanwhile, so outages and incidents end at the last judged second, and
// probes under way (they only timed out because of the standby) are dropped.
func (r *runner) checkGap(now time.Time) {
	now = now.Round(0) // the monotonic clock may stop during standby
	last := r.alive
	r.alive = now
	d := now.Sub(last)
	if last.IsZero() || d >= -gapAfter && d <= gapAfter {
		return
	}
	r.drainTicks(true)
	end := r.lastTick.Add(interval)
	if r.lastTick.IsZero() {
		end = last
	}
	r.closeFault(end)
	r.closeIncident()
	r.closeEpisodes(r.seq, true)
	r.recent = nil
	for _, z := range r.zones {
		z.streak = 0
	}
	r.settling = now.Add(20 * time.Second)
	text := "Der Computer hat " + d.Round(time.Second).String() + " nicht gemessen (Standby, Ruhezustand oder Stillstand). Dieser Zeitraum zählt weder als Ausfall noch als gemessene Zeit."
	if d < 0 {
		text = "Die Uhr des Computers wurde um " + (-d).Round(time.Second).String() + " zurückgestellt."
	}
	r.logEvent(store.Event{T: end.UnixMilli(), Kind: KindSession, Severity: "warn", Title: "Messung unterbrochen", Detail: text})
	if r.ctx != nil {
		r.rediscover() // possibly another network now
	}
}

// rotateAfter is the minimum length of a session that is split at midnight.
var rotateAfter = 6 * time.Hour

// rotate splits a continuous measurement at midnight: the current session
// ends at the moment the next one begins. Sessions stay small enough to
// evaluate, and old ones can be deleted while the measurement goes on.
func (r *runner) rotate(at time.Time) {
	if r.lastTick.IsZero() || at.Before(r.started.Add(rotateAfter)) || at.Local().Format(time.DateOnly) == r.lastTick.Local().Format(time.DateOnly) {
		return
	}
	sid, err := r.m.newSession(r.target, r.dst, r.hops, at)
	if err != nil {
		log.Printf("Tageswechsel: %v", err) // measurement goes on in the old session
		return
	}
	r.closeIncident()
	r.closeEpisodes(r.seq, true)
	fault := r.fault
	if fault != "" {
		r.endFault(at, "Ausfall dauert an, Fortsetzung in Messung #"+fmt.Sprint(sid))
	}
	r.logEvent(store.Event{T: at.UnixMilli(), Kind: KindSession, Severity: "info", Title: fmt.Sprintf("Tageswechsel: Fortsetzung in Messung #%d", sid)})
	old := r.sid
	r.m.store.CopyNote(old, sid)
	r.m.store.EndSession(old, at)
	r.sid, r.started = sid, at
	for _, z := range r.zones {
		z.stats = metrics.Stats{}
	}
	r.realLost = map[string]int{}
	r.m.setStatus(func(s *Status) { s.SessionID, s.Continues = sid, old })
	r.logEvent(store.Event{T: at.UnixMilli(), Kind: KindSession, Severity: "info", Title: fmt.Sprintf("Fortsetzung von Messung #%d: %s (%s)", old, r.target, r.dst),
		Detail: "Route: " + describePath(r.hops, r.names) + ". Messpunkte: " + repsText(r.reps) + "."})
	if fault != "" {
		r.beginFault(fault, at)
	}
}

// rediscover traces the path again in the background; a changed path is
// applied (and logged) by the loop.
func (r *runner) rediscover() {
	ctx := r.ctx
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		if hops, err := path.Discover(ctx, r.m.prober, r.dst, nil); err == nil && len(hops) > 0 {
			select {
			case r.pathUpdates <- hops:
			default:
			}
		}
	}()
}

// fire sends one probe per series without blocking the loop. All probes of
// one call form a tick that is judged as a whole.
func (r *runner) fire(ctx context.Context, wg *sync.WaitGroup) {
	r.seq++
	t := &tick{seq: r.seq, at: time.Now(), order: r.seriesOrder(), result: map[string]time.Duration{}, sent: map[string]time.Time{}}
	for _, c := range r.custom {
		t.custom = append(t.custom, c.s)
	}
	r.ticks[t.seq] = t
	r.drainTicks(false)
	for _, rep := range r.reps {
		r.probeOne(ctx, wg, t.seq, string(rep.Zone), rep.Addr, rep.TTL, rep.Direct)
	}
	isRep := map[netip.Addr]bool{}
	for _, rep := range r.reps {
		isRep[rep.Addr] = true
	}
	for addr, h := range r.hopMode {
		a, err := netip.ParseAddr(addr)
		if err != nil || isRep[a] {
			continue // zone representatives are measured already
		}
		r.probeOne(ctx, wg, t.seq, HopKey(addr), a, h.ttl, h.direct)
	}
	for _, c := range r.custom {
		if c.port > 0 {
			r.probeTCP(ctx, wg, t.seq, c.s.key, c.addr, c.port)
			continue
		}
		r.probeOne(ctx, wg, t.seq, c.s.key, c.addr, 0, true)
	}
}

// probeTCP measures a TCP handshake without blocking the loop.
func (r *runner) probeTCP(ctx context.Context, wg *sync.WaitGroup, seq int, key string, addr netip.Addr, port int) {
	timeout := r.cfg.ProbeTimeout()
	wg.Add(1)
	go func() {
		defer wg.Done()
		res := probe.TCPConnect(ctx, addr, port, timeout)
		if ctx.Err() != nil {
			return
		}
		out := result{seq: seq, zone: key, at: res.Sent, rtt: -1}
		if res.Kind == probe.EchoReply {
			out.rtt = res.RTT
		}
		select {
		case r.results <- out:
		case <-ctx.Done():
		}
	}()
}

// customPoint is an enabled, resolved user-defined measuring point.
type customPoint struct {
	s    series
	addr netip.Addr
	port int // > 0: TCP connect check instead of ping
}

func (r *runner) setCustom(cs []CustomStatus) {
	r.custom = nil
	for _, c := range cs {
		a, err := netip.ParseAddr(c.IP)
		if (!c.Enabled && !c.TCP) || err != nil {
			continue // ping and TCP check both switched off
		}
		label := c.Host
		if c.Name != "" {
			label = c.Name + " (" + c.Host + ")"
		}
		role := r.cfg.Role(c.Zone)
		if role == "" {
			role = ZoneNone // zone was deleted
		}
		if role == ZoneNone {
			label += " – nicht gewertet"
		}
		if c.Enabled {
			r.custom = append(r.custom, customPoint{addr: a,
				s: series{key: DevKey(c.Host), zone: path.Zone(role), group: c.Zone, addr: c.IP, label: "Gerät " + label}})
		}
		if c.TCP {
			port := c.Port
			if port <= 0 {
				port = 443
			}
			r.custom = append(r.custom, customPoint{addr: a, port: port,
				s: series{key: TCPKey(c.Host), zone: path.Zone(role), group: c.Zone, addr: c.IP,
					label: fmt.Sprintf("Gerät %s TCP:%d", label, port)}})
		}
	}
}

// drainTicks judges completed ticks strictly in order. Overdue ticks count
// missing results as loss. When the measurement stops or was interrupted
// (all), ticks still waiting for answers are dropped: nobody knows whether
// the answers would have come.
func (r *runner) drainTicks(all bool) {
	for ; r.nextSeq <= r.seq; r.nextSeq++ {
		t, ok := r.ticks[r.nextSeq]
		if !ok {
			continue
		}
		complete := len(t.result) >= len(t.order)+len(t.custom)
		overdue := r.seq-t.seq > int(r.cfg.ProbeTimeout()/interval)+2
		if !complete && !overdue && !all {
			return
		}
		delete(r.ticks, r.nextSeq)
		if complete || overdue {
			r.finishTick(t)
		}
	}
}

func (r *runner) probeOne(ctx context.Context, wg *sync.WaitGroup, seq int, key string, addr netip.Addr, ttl int, direct bool) {
	timeout := r.cfg.ProbeTimeout()
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := probe.Request{Dst: addr, Timeout: timeout}
		want := probe.EchoReply
		if !direct {
			req = probe.Request{Dst: r.dst, TTL: ttl, Timeout: timeout}
			want = probe.TimeExceeded
		}
		res, err := r.m.prober.Probe(ctx, req)
		if ctx.Err() != nil {
			return
		}
		out := result{seq: seq, zone: key, at: res.Sent, rtt: -1}
		if out.at.IsZero() {
			out.at = time.Now()
		}
		if err == nil && res.Kind == want {
			out.rtt = res.RTT
		}
		select {
		case r.results <- out:
		case <-ctx.Done():
		}
	}()
}

// syncWatched aligns the individually probed hops with the watch list and
// the current path. New hops start TTL-limited and switch to direct echo
// once they are known to answer it.
func (r *runner) syncWatched() {
	r.m.mu.Lock()
	watched := make(map[string]bool, len(r.m.watched))
	for a := range r.m.watched {
		watched[a] = true
	}
	r.m.mu.Unlock()

	ttls := map[string]int{}
	for _, h := range r.hops {
		if h.Responsive && h.Addr != r.dst.String() {
			if _, ok := ttls[h.Addr]; !ok {
				ttls[h.Addr] = h.TTL
			}
		}
	}
	for addr := range r.hopMode {
		if _, ok := ttls[addr]; !ok || !watched[addr] {
			delete(r.hopMode, addr)
		}
	}
	for addr := range watched {
		ttl, ok := ttls[addr]
		if !ok {
			continue
		}
		if h, ok := r.hopMode[addr]; ok {
			h.ttl = ttl
			continue
		}
		r.hopMode[addr] = &hopProbe{ttl: ttl}
		a, _ := netip.ParseAddr(addr)
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			if path.AnswersEcho(r.ctx, r.m.prober, a) {
				r.post(func(r *runner) {
					if h, ok := r.hopMode[addr]; ok {
						h.direct = true
					}
				})
			}
		}()
	}
}

// findReps determines the measuring points of a route in the background (that
// needs pings and must not delay the measurement) and applies them.
func (r *runner) findReps(hops []path.Hop, apply func(r *runner, reps []path.Representative)) {
	r.pathGen++
	gen := r.pathGen
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		reps := path.Representatives(r.ctx, r.m.prober, hops, r.dst)
		r.post(func(r *runner) {
			if gen != r.pathGen {
				return // a newer route is being evaluated
			}
			for i := range reps { // no answer during an outage is no reason to measure differently
				for _, old := range r.reps {
					reps[i].Direct = reps[i].Direct || old.Addr == reps[i].Addr && old.Direct
				}
			}
			apply(r, reps)
		})
	}()
}

// reclassify applies changed zone overrides to the current path.
func (r *runner) reclassify(ov map[string]path.Zone) {
	hops := slices.Clone(r.hops)
	path.Classify(hops, ov)
	r.findReps(hops, func(r *runner, reps []path.Representative) {
		oldReps := r.reps
		r.hops, r.reps = hops, reps
		r.logEvent(store.Event{Kind: KindZones, Severity: "info", Title: "Zonen vom Benutzer geändert",
			Detail: "Route: " + describePath(r.hops, r.names) + ". Messpunkte: " + repsText(oldReps) + " → " + repsText(r.reps) + "."})
		r.closeFault(time.Now())
		for _, z := range path.Zones {
			r.zones[z].streak = 0
		}
		r.m.store.SavePath(r.sid, time.Now(), hops)
		r.m.setStatus(func(s *Status) { s.Hops, s.Reps = hops, reps })
	})
}

// handle takes one probe result: shown live at once, stored and judged as
// soon as its tick is complete.
func (r *runner) handle(res result) {
	t := r.ticks[res.seq]
	if t == nil {
		return // measured before an interruption
	}
	ms := -1.0
	if res.rtt >= 0 {
		ms = float64(res.rtt) / float64(time.Millisecond)
	}
	r.pending = append(r.pending, LiveSample{Zone: res.zone, T: res.at.UnixMilli(), RTTMs: ms})
	t.result[res.zone] = res.rtt
	t.sent[res.zone] = res.at
	r.drainTicks(false)
}

// judgeOutage attributes an outage to the first zone from which on every
// measured zone up to the target is down. Losses at an intermediate zone
// while the target still answers are ICMP rate limiting / silent hops and
// are not counted as outage. An outage lasts until the target answers.
func (r *runner) judgeOutage(t *tick, lost []bool) {
	var zones []path.Zone
	for i, s := range t.order {
		if isExtraKey(s.key) {
			continue
		}
		z := r.zones[s.zone]
		zones = append(zones, s.zone)
		if !lost[i] {
			z.streak = 0
			continue
		}
		if z.streak == 0 {
			z.streakStart = t.at
		}
		z.streak++
	}
	if len(zones) == 0 {
		return
	}
	downFrom := func(n int) path.Zone {
		z := path.Zone("")
		for i := len(zones) - 1; i >= 0 && r.zones[zones[i]].streak >= max(1, n); i-- {
			z = zones[i]
		}
		return z
	}
	target := r.zones[zones[len(zones)-1]]
	if r.fault == "" {
		if target.streak >= r.cfg.OutageAfter {
			// One second tolerance: the probes do not fail all at once.
			r.beginFault(downFrom(r.cfg.OutageAfter-1), target.streakStart)
		}
		return
	}
	if target.streak == 0 {
		r.closeFault(t.at)
		return
	}
	// The cause may move while the outage goes on (first the provider,
	// then the router restarts), but single answers do not split it.
	z := downFrom(1)
	if z == r.fault {
		r.faultNext, r.faultNextN = "", 0
		return
	}
	if z != r.faultNext {
		r.faultNext, r.faultNextN, r.faultNextT = z, 0, t.at
	}
	if r.faultNextN++; r.faultNextN >= splitAfter {
		since := r.faultNextT
		r.closeFault(since)
		r.beginFault(z, since)
	}
}

func (r *runner) beginFault(fault path.Zone, since time.Time) {
	r.fault, r.faultSince, r.faultNext, r.faultNextN = fault, since, "", 0
	r.m.store.StartOutage(r.sid, string(fault), since)
	r.logEvent(store.Event{T: since.UnixMilli(), Kind: KindOutageStart, Severity: "crit", Zone: string(fault),
		Title:  fmt.Sprintf("AUSFALL: keine Verbindung ab Zone %s", fault),
		Detail: fmt.Sprintf("Mindestens %d Sekunden in Folge keine Antwort ab %s bis zum Ziel. Ursache im Bereich %s. Route wird zur Kontrolle neu ermittelt.", r.cfg.OutageAfter, fault, zoneText(fault))})
	if r.ctx != nil {
		r.rediscover()
	}
	ev := OutageEvent{Zone: fault, Since: since.UnixMilli(), Active: true}
	r.m.setStatus(func(s *Status) { s.Outage = &ev })
	r.m.emit(EvOutage, ev)
}

func (r *runner) closeFault(now time.Time) {
	if r.fault == "" {
		return
	}
	r.endFault(now, "Verbindung wieder da.")
	if r.ctx != nil {
		r.rediscover()
	}
}

func (r *runner) endFault(now time.Time, note string) {
	if now.Before(r.faultSince) {
		now = r.faultSince
	}
	r.m.store.EndOutage(r.sid, string(r.fault), now)
	d := now.Sub(r.faultSince).Round(time.Second)
	r.logEvent(store.Event{T: now.UnixMilli(), Kind: KindOutageEnd, Severity: "ok", Zone: string(r.fault), Count: int(d / time.Second),
		Title:  fmt.Sprintf("Ausfall beendet (Zone %s, Dauer %s)", r.fault, d),
		Detail: fmt.Sprintf("%s Ausfall von %s bis %s.", note, r.faultSince.Format("15:04:05"), now.Format("15:04:05"))})
	r.m.setStatus(func(s *Status) { s.Outage = nil })
	r.m.emit(EvOutage, OutageEvent{Zone: r.fault, Since: now.UnixMilli(), Active: false})
	r.fault = ""
}

func (r *runner) flushLive() {
	if len(r.pending) > 0 {
		r.m.emit(EvSamples, r.pending)
		r.pending = nil
	}
	stats := map[path.Zone]metrics.Summary{}
	for _, rep := range r.reps {
		stats[rep.Zone] = r.zones[rep.Zone].stats.Summary()
	}
	r.m.emit(EvStats, stats)
	real := make(map[string]int, len(r.realLost))
	for k, v := range r.realLost {
		real[k] = v
	}
	r.m.emit(EvRealLoss, real)

	warning := ""
	if err := r.m.store.WriteError(); err != nil {
		warning = "Messwerte können gerade nicht gespeichert werden (" + err.Error() + "). Die Messung läuft weiter, die Werte werden nachgetragen, sobald es wieder geht. Bitte freien Speicherplatz prüfen."
	}
	if warning != r.warning {
		r.warning = warning
		r.m.setStatus(func(s *Status) { s.Warning = warning })
	}
}

// EvRealLoss carries per series the number of losses that reached the target
// (as opposed to ICMP rate limiting at a single hop).
const EvRealLoss = "realloss"

func (r *runner) updatePath(hops []path.Hop) {
	if samePath(r.hops, hops) {
		return
	}
	path.Classify(hops, r.m.overrides())
	if !acceptPath(r.hops, hops, r.dst) {
		// Typical during an outage: nothing behind the broken spot answers,
		// so the trace ends early. Adopting it would drop measuring points
		// (e.g. ISP_EDGE) exactly when they matter; keep the known path.
		r.logEvent(store.Event{Kind: KindPath, Severity: "info", Title: "Route unvollständig ermittelt – bisherige Route bleibt",
			Detail: "Der Traceroute kam nur bis " + describePath(hops, r.names) + " (vermutlich wegen der laufenden Störung). " +
				"Die Messpunkte bleiben unverändert: " + repsText(r.reps) + "."})
		return
	}
	r.findReps(hops, func(r *runner, reps []path.Representative) {
		old, oldReps := r.hops, r.reps
		r.hops, r.reps = hops, reps
		r.syncWatched()
		detail := "Änderung: " + diffPath(old, hops) + ". Neue Route: " + describePath(hops, r.names) + "."
		if repsText(oldReps) != repsText(reps) {
			detail += " Messpunkte: " + repsText(oldReps) + " → " + repsText(reps) + "."
		}
		r.logEvent(store.Event{Kind: KindPathChange, Severity: "warn", Title: "Routenwechsel erkannt", Detail: detail})
		r.m.store.SavePath(r.sid, time.Now(), hops)
		r.m.setStatus(func(s *Status) { s.Hops, s.Reps = hops, reps })
		r.m.emit(EvPath, hops)
	})
}

func samePath(a, b []path.Hop) bool {
	var ra, rb []string
	for _, h := range a {
		if h.Responsive {
			ra = append(ra, h.Addr)
		}
	}
	for _, h := range b {
		if h.Responsive {
			rb = append(rb, h.Addr)
		}
	}
	if len(ra) != len(rb) {
		return false
	}
	for i := range ra {
		if ra[i] != rb[i] {
			return false
		}
	}
	return true
}

// acceptPath decides whether a newly traced path replaces the current one.
// A path that reaches the target always does; one that ends early only if
// the current one did not reach the target either and the new one is not
// shorter (the target may simply not answer traceroutes).
func acceptPath(cur, next []path.Hop, dst netip.Addr) bool {
	reaches := func(hs []path.Hop) bool {
		return len(hs) > 0 && hs[len(hs)-1].Addr == dst.String()
	}
	responsive := func(hs []path.Hop) int {
		n := 0
		for _, h := range hs {
			if h.Responsive {
				n++
			}
		}
		return n
	}
	if len(cur) == 0 || reaches(next) {
		return true
	}
	return !reaches(cur) && responsive(next) >= responsive(cur)
}
