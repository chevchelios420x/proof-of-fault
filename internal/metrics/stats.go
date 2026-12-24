package metrics

import "time"

// Stats keeps running statistics in constant memory, for the live view of
// measurements that run for days. Percentiles come from a histogram with
// 0.01 ms steps below 100 ms, 0.1 ms below 1 s and 1 ms below 10 s.
type Stats struct {
	sent, received int
	sum            float64
	min, max       time.Duration
	jitter         Jitter
	hist           [binsFine + binsMid + binsCoarse + 1]uint32
}

const (
	binsFine   = 10000 // 10 µs up to 100 ms
	binsMid    = 9000  // 100 µs up to 1 s
	binsCoarse = 9000  // 1 ms up to 10 s
)

// Add feeds one probe; a negative value marks a loss.
func (s *Stats) Add(rtt time.Duration) {
	s.sent++
	if rtt < 0 {
		return
	}
	if s.received == 0 || rtt < s.min {
		s.min = rtt
	}
	s.max = max(s.max, rtt)
	s.received++
	s.sum += ms(rtt)
	s.jitter.Add(rtt)
	us := int(rtt / time.Microsecond)
	switch {
	case us < 100_000:
		s.hist[us/10]++
	case us < 1_000_000:
		s.hist[binsFine+(us-100_000)/100]++
	case us < 10_000_000:
		s.hist[binsFine+binsMid+(us-1_000_000)/1000]++
	default:
		s.hist[len(s.hist)-1]++
	}
}

// Summary returns the current statistics.
func (s *Stats) Summary() Summary {
	out := Summary{Sent: s.sent, Received: s.received}
	if s.sent > 0 {
		out.LossPct = 100 * float64(s.sent-s.received) / float64(s.sent)
	}
	if s.received == 0 {
		return out
	}
	out.MinMs, out.MaxMs, out.AvgMs = ms(s.min), ms(s.max), s.sum/float64(s.received)
	out.JitterMs = ms(s.jitter.Value())
	res := []*float64{&out.P50Ms, &out.P95Ms, &out.P99Ms}
	n, next := 0, 0
	for i, c := range s.hist {
		n += int(c)
		for next < 3 && n > int([]float64{0.50, 0.95, 0.99}[next]*float64(s.received-1)) {
			*res[next] = min(max(binMs(i), out.MinMs), out.MaxMs)
			next++
		}
		if next == 3 {
			break
		}
	}
	return out
}

// binMs is the middle of histogram bin i.
func binMs(i int) float64 {
	switch {
	case i < binsFine:
		return (float64(i) + 0.5) / 100
	case i < binsFine+binsMid:
		return 100 + (float64(i-binsFine)+0.5)/10
	case i < binsFine+binsMid+binsCoarse:
		return 1000 + float64(i-binsFine-binsMid) + 0.5
	}
	return 1e9 // limited to the maximum by the caller
}
