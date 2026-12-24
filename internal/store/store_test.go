package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sample(id int64, at time.Time) Sample {
	return Sample{SessionID: id, Zone: "WAN", At: at, RTT: time.Millisecond}
}

func TestAbortedSessionIsClosed(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.db")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	id, _ := s.CreateSession("a", "1.1.1.1", nil, t0)
	s.AddSample(sample(id, t0.Add(10*time.Second)))
	s.StartOutage(id, "WAN", t0.Add(5*time.Second))
	s.Close() // without EndSession, like a crash
	if s, err = Open(p); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	x, _ := s.Session(id)
	if x.EndedAt != t0.Add(11*time.Second).UnixMilli() {
		t.Fatalf("ended %d, started %d", x.EndedAt, x.StartedAt)
	}
	if o, _ := s.Outages(id); len(o) != 1 || o[0].Seconds != 6 {
		t.Fatalf("outages %+v", o)
	}
}

func TestWritesAreRepeated(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t0 := time.Now()
	id, _ := s.CreateSession("a", "1.1.1.1", nil, t0)
	if _, err := s.db.Exec(`PRAGMA query_only=1`); err != nil { // like a full disk
		t.Fatal(err)
	}
	s.AddSample(sample(id, t0))
	s.AddEvent(id, Event{T: t0.UnixMilli(), Title: "x"})
	s.flush()
	if s.WriteError() == nil {
		t.Fatal("write problem not reported")
	}
	s.db.Exec(`PRAGMA query_only=0`)
	s.AddSample(sample(id, t0.Add(time.Second)))
	ss, _ := s.Samples(id)
	evs, _ := s.Events(id)
	if len(ss) != 2 || len(evs) != 1 || s.WriteError() != nil {
		t.Fatalf("samples %d events %d err %v", len(ss), len(evs), s.WriteError())
	}
}

func TestDeleteKeepsIDsAndRemovesRows(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.db")
	s, _ := Open(p)
	t0 := time.Now().Add(-48 * time.Hour)
	id, _ := s.CreateSession("a", "1.1.1.1", nil, t0)
	for i := 0; i < 12000; i++ {
		s.AddSample(sample(id, t0.Add(time.Duration(i)*time.Second)))
	}
	s.EndSession(id, t0.Add(4*time.Hour))
	run, _ := s.CreateSession("a", "1.1.1.1", nil, time.Now())
	if n, err := s.DeleteSessionsBefore(time.Now().Add(-24 * time.Hour)); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if l, _ := s.Sessions(); len(l) != 1 || l[0].ID != run {
		t.Fatalf("%+v", l)
	}
	s.Close() // may interrupt the background deletion
	s, _ = Open(p)
	defer s.Close()
	for i := 0; ; i++ {
		var n int
		s.ro.QueryRow(`SELECT COUNT(*) FROM sample`).Scan(&n)
		if n == 0 {
			break
		}
		if i > 100 {
			t.Fatalf("%d rows left", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.DeleteSession(run)
	if next, _ := s.CreateSession("a", "1.1.1.1", nil, time.Now()); next <= run {
		t.Fatalf("ID %d reused", next)
	}
	if _, err := s.Session(run); err == nil || !strings.Contains(err.Error(), "nicht gefunden") {
		t.Fatal(err)
	}
}
