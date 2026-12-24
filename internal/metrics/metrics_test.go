package metrics

import (
	"math"
	"testing"
	"time"
)

func TestJitterConstantRTTIsZero(t *testing.T) {
	var j Jitter
	for i := 0; i < 100; i++ {
		j.Add(20 * time.Millisecond)
	}
	if j.Value() != 0 {
		t.Fatalf("jitter = %v, want 0", j.Value())
	}
}

func TestJitterConvergesToAlternatingDelta(t *testing.T) {
	var j Jitter
	for i := 0; i < 1000; i++ {
		if i%2 == 0 {
			j.Add(10 * time.Millisecond)
		} else {
			j.Add(20 * time.Millisecond)
		}
	}
	if got := j.Value(); math.Abs(float64(got-10*time.Millisecond)) > float64(time.Microsecond) {
		t.Fatalf("jitter = %v, want ~10ms", got)
	}
}

func TestPercentile(t *testing.T) {
	v := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	cases := map[float64]float64{0: 1, 50: 5.5, 100: 10, 90: 9.1}
	for p, want := range cases {
		if got := Percentile(v, p); math.Abs(got-want) > 1e-9 {
			t.Errorf("P%v = %v, want %v", p, got, want)
		}
	}
}

func TestSummarizeLoss(t *testing.T) {
	s := Summarize([]time.Duration{10 * time.Millisecond, -1, 30 * time.Millisecond, -1})
	if s.Sent != 4 || s.Received != 2 || s.LossPct != 50 {
		t.Fatalf("unexpected summary %+v", s)
	}
	if s.MinMs != 10 || s.MaxMs != 30 || s.AvgMs != 20 {
		t.Fatalf("unexpected latency stats %+v", s)
	}
}

func TestStatsMatchesSummarize(t *testing.T) {
	var s Stats
	var all []time.Duration
	x := uint32(1)
	for i := 0; i < 20000; i++ {
		x = x*1664525 + 1013904223
		d := time.Duration(5000+x%40000) * time.Microsecond
		if i%50 == 0 {
			d = time.Duration(x%4000) * time.Millisecond
		}
		if i%97 == 0 {
			d = -1
		}
		all = append(all, d)
		s.Add(d)
	}
	a, b := Summarize(all), s.Summary()
	if a.Sent != b.Sent || a.Received != b.Received || a.MinMs != b.MinMs || a.MaxMs != b.MaxMs || math.Abs(a.JitterMs-b.JitterMs) > 1e-6 || math.Abs(a.AvgMs-b.AvgMs) > 1e-6 {
		t.Fatalf("%+v\n%+v", a, b)
	}
	for _, p := range [][2]float64{{a.P50Ms, b.P50Ms}, {a.P95Ms, b.P95Ms}, {a.P99Ms, b.P99Ms}} {
		if math.Abs(p[0]-p[1]) > 0.05+0.005*p[0] {
			t.Errorf("percentile %v, want %v", p[1], p[0])
		}
	}
}
