// Package report builds evaluations of a stored session and exports them as
// CSV or a self-contained HTML document (printable to PDF).
package report

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/chevchelios420x/proof-of-fault/internal/config"
	"github.com/chevchelios420x/proof-of-fault/internal/docsis"
	"github.com/chevchelios420x/proof-of-fault/internal/metrics"
	"github.com/chevchelios420x/proof-of-fault/internal/netinfo"
	"github.com/chevchelios420x/proof-of-fault/internal/path"
	"github.com/chevchelios420x/proof-of-fault/internal/store"
)

// Peak is one of the highest latencies of a zone.
type Peak struct {
	T     int64   `json:"t"` // unix ms
	RTTMs float64 `json:"rttMs"`
}

// ZoneReport holds the evaluation of one zone.
type ZoneReport struct {
	Zone    path.Zone       `json:"zone"`
	Summary metrics.Summary `json:"summary"`
	Peaks   []Peak          `json:"peaks"`
	// SpikesOver100 counts samples above the "high latency" setting (default 100 ms).
	SpikesOver100 int `json:"spikesOver100"`
}

// Report is the complete evaluation of a session.
type Report struct {
	Session       store.SessionInfo  `json:"session"`
	GeneratedAt   int64              `json:"generatedAt"`
	DurationSec   float64            `json:"durationSec"`
	Hops          []path.Hop         `json:"hops"`
	PathChanges   int                `json:"pathChanges"`
	Zones         []ZoneReport       `json:"zones"`
	Outages       []store.Outage     `json:"outages"`
	OutageSeconds map[string]float64 `json:"outageSeconds"`
	Diagnosis     Diagnosis          `json:"diagnosis"`
	Events        []store.Event      `json:"events"`
	Incidents     []store.Incident   `json:"incidents"`
	HighLatencyMs float64            `json:"highLatencyMs"`
	ZoneDefs      []config.ZoneDef   `json:"zoneDefs"`
	Net           *netinfo.Snapshot  `json:"net"` // network setup at measurement start
	Docsis        []docsis.Snapshot  `json:"docsis"`
	// DOCSIS readings taken around each incident (by incident ID).
	IncidentDocsis map[int64][]docsis.Snapshot `json:"incidentDocsis"`
	DataSHA256     string                      `json:"dataSha256"`
}

// Series is the chart data of a session (aligned per zone).
type Series struct {
	Zone  path.Zone `json:"zone"`
	T     []int64   `json:"t"`   // unix ms
	RTTMs []float64 `json:"rtt"` // -1 = loss
}

// maxSeriesPoints limits the chart data of one series. A day is delivered
// completely, longer measurements are thinned out.
const maxSeriesPoints = 100_000

// collector evaluates the samples of one series.
type collector struct {
	rtts   []time.Duration // zones only
	peaks  []Peak
	over   int
	series Series
	step   int64 // ms per chart point, 0 = every sample
}

func (c *collector) add(s store.Sample, highMs float64, zone bool) {
	t, v := s.At.UnixMilli(), -1.0
	if s.RTT >= 0 {
		v = float64(s.RTT) / float64(time.Millisecond)
	}
	if zone {
		c.rtts = append(c.rtts, s.RTT)
		if v > highMs {
			c.over++
		}
		if n := len(c.peaks); v >= 0 && (n < 10 || v > c.peaks[n-1].RTTMs) {
			i := sort.Search(n, func(i int) bool { return c.peaks[i].RTTMs < v })
			c.peaks = slices.Insert(c.peaks, i, Peak{T: t, RTTMs: v})
			c.peaks = c.peaks[:min(len(c.peaks), 10)]
		}
	}
	// Thinned out: the highest value of each step, a loss wins.
	if n := len(c.series.T); c.step > 0 {
		t -= t % c.step
		if n > 0 && c.series.T[n-1] == t {
			if last := c.series.RTTMs[n-1]; last >= 0 && (v < 0 || v > last) {
				c.series.RTTMs[n-1] = v
			}
			return
		}
	}
	c.series.T = append(c.series.T, t)
	c.series.RTTMs = append(c.series.RTTMs, v)
}

// Build evaluates a session. The checksum of the raw data is only needed for
// documents and takes long for big measurements.
func Build(st *store.Store, id int64, checksum bool) (Report, []Series, error) {
	var rep Report
	info, err := st.Session(id)
	if err != nil {
		return rep, nil, err
	}
	outages, err := st.Outages(id)
	if err != nil {
		return rep, nil, err
	}
	hopsJSON, _ := st.LatestPath(id)
	json.Unmarshal([]byte(hopsJSON), &rep.Hops)
	names := st.HopNames()
	for i := range rep.Hops {
		rep.Hops[i].Name = names[rep.Hops[i].Addr]
	}

	rep.Session = info
	if len(info.NetInfo) > 0 {
		var n netinfo.Snapshot
		if json.Unmarshal(info.NetInfo, &n) == nil {
			rep.Net = &n
		}
	}
	rep.GeneratedAt = time.Now().UnixMilli()
	end := info.EndedAt
	if end == 0 {
		end = time.Now().UnixMilli()
	}
	rep.DurationSec = float64(end-info.StartedAt) / 1000
	rep.Outages = outages
	rep.OutageSeconds = map[string]float64{}
	for _, o := range outages {
		rep.OutageSeconds[o.Zone] += o.Seconds
	}

	cfg := st.Settings()
	rep.ZoneDefs = cfg.Zones
	rep.HighLatencyMs = cfg.HighLatencyMs
	first, last, err := st.SampleRange(id)
	if err != nil {
		return rep, nil, err
	}
	step := int64(0)
	if secs := (last - first) / 1e9; secs > 2*maxSeriesPoints {
		step = (secs/maxSeriesPoints + 1) * 1000
	}
	byZone := map[string]*collector{}
	take := func(s store.Sample) {
		c := byZone[s.Zone]
		if c == nil {
			c = &collector{series: Series{Zone: path.Zone(s.Zone)}, step: step}
			byZone[s.Zone] = c
		}
		c.add(s, rep.HighLatencyMs, slices.Contains(path.Zones, path.Zone(s.Zone)))
	}
	if checksum {
		h := sha256.New()
		err = st.EachSample(id, 0, func(s store.Sample) error {
			take(s)
			h.Write([]byte(csvLine(s)))
			return nil
		})
		rep.DataSHA256 = hex.EncodeToString(h.Sum(nil))
	} else {
		var zones []string
		zones, err = st.SampleZones(id)
		for _, z := range zones {
			if err != nil {
				break
			}
			err = st.EachZoneSample(id, z, 0, math.MaxInt64, func(ns, us int64) {
				s := store.Sample{SessionID: id, Zone: z, At: time.Unix(0, ns), RTT: -1}
				if us >= 0 {
					s.RTT = time.Duration(us) * time.Microsecond
				}
				take(s)
			})
		}
	}
	if err != nil {
		return rep, nil, err
	}

	var series []Series
	for _, z := range path.Zones {
		c := byZone[string(z)]
		if c == nil {
			continue
		}
		rep.Zones = append(rep.Zones, ZoneReport{Zone: z, Summary: metrics.Summarize(c.rtts), Peaks: c.peaks, SpikesOver100: c.over})
		c.rtts = nil
		series = append(series, c.series)
	}
	// Individually watched hops: chart lines only, not part of the zone stats.
	var extra []string
	for k := range byZone {
		if !slices.Contains(path.Zones, path.Zone(k)) {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		series = append(series, byZone[k].series)
	}
	rep.Events, err = st.Events(id)
	if err != nil {
		return rep, nil, err
	}
	rep.Incidents, err = st.Incidents(id)
	if err != nil {
		return rep, nil, err
	}
	if raws, err := st.DocsisSnapshots(id); err == nil {
		for _, r := range raws {
			var s docsis.Snapshot
			if json.Unmarshal(r, &s) == nil {
				rep.Docsis = append(rep.Docsis, s)
			}
		}
	}
	rep.IncidentDocsis = map[int64][]docsis.Snapshot{}
	for _, in := range rep.Incidents {
		rep.IncidentDocsis[in.ID] = DocsisAround(rep.Docsis, in.T, in.End)
	}
	rep.Diagnosis = DiagnoseAll(rep.Events, rep.Incidents)
	addDocsisDiagnosis(&rep.Diagnosis, rep.Docsis, rep.IncidentDocsis)
	rep.PathChanges = rep.Diagnosis.RouteChanges
	return rep, series, nil
}

// Live returns event log and diagnosis of a session without loading samples.
func Live(st *store.Store, id int64) (Diagnosis, []store.Event, []store.Incident, error) {
	evs, err := st.Events(id)
	if err != nil {
		return Diagnosis{}, nil, nil, err
	}
	ins, err := st.Incidents(id)
	if err != nil {
		return Diagnosis{}, nil, nil, err
	}
	return DiagnoseAll(evs, ins), evs, ins, nil
}

// docsisMargin is how far before/after an incident readings are related to
// it (the incident triggers a reading at start and end anyway).
const docsisMargin = 90 * 1000 // ms

// DocsisAround returns the DOCSIS readings from shortly before an incident
// until shortly after it.
func DocsisAround(all []docsis.Snapshot, start, end int64) []docsis.Snapshot {
	var out []docsis.Snapshot
	for _, s := range all {
		if s.T >= start-docsisMargin && s.T <= end+docsisMargin {
			out = append(out, s)
		}
	}
	return out
}

// addDocsisDiagnosis adds the cable line findings to the diagnosis.
func addDocsisDiagnosis(d *Diagnosis, all []docsis.Snapshot, around map[int64][]docsis.Snapshot) {
	if len(all) == 0 {
		return
	}
	bad, crit := 0, 0
	var nonCorr int64
	for _, s := range all {
		switch s.Status {
		case "warning":
			bad++
		case "critical":
			bad++
			crit++
		}
		nonCorr += s.NonCorrDelta
	}
	line := fmt.Sprintf("DOCSIS-Leitungswerte der FRITZ!Box: %d Abfragen, davon %d auffällig (%d kritisch); insgesamt %d neue nicht korrigierbare Fehler.", len(all), bad, crit, nonCorr)
	near := 0
	for _, list := range around {
		for _, s := range list {
			if s.Status != "good" || s.NonCorrDelta > 0 {
				near++
				break
			}
		}
	}
	if len(around) > 0 {
		line += fmt.Sprintf(" Bei %d von %d Störungen waren die Leitungswerte rund um die Störung auffällig – ein Hinweis auf ein Problem der Kabelstrecke (Anbieter).", near, len(around))
	}
	d.Explanation = append(d.Explanation, line)
}
