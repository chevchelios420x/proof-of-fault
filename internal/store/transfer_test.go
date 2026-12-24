package store

import (
	"archive/zip"
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExportImportRoundTrip(t *testing.T) {
	src, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	id, _ := src.CreateSession("example.org", "192.0.2.1", map[string]string{"os": "test"}, time.Unix(1_760_000_000, 0))
	src.SetSessionNote(id, "Testnotiz")
	t0 := time.Unix(1_760_000_000, 123456789)
	src.AddSample(Sample{SessionID: id, Zone: "WAN", At: t0, RTT: 12345 * time.Microsecond})
	src.AddSample(Sample{SessionID: id, Zone: "WAN", At: t0.Add(time.Second), RTT: -1})
	src.AddEvent(id, Event{T: t0.UnixMilli(), Kind: "loss", Severity: "warn", Title: "Verlust"})
	src.AddIncident(id, Incident{T: t0.UnixMilli(), End: t0.UnixMilli() + 1000, Class: "isp", Title: "x"})
	src.StartOutage(id, "WAN", t0)
	src.EndSession(id, t0.Add(2*time.Second))

	var buf bytes.Buffer
	if err := src.ExportSession(&buf, id, "test"); err != nil {
		t.Fatal(err)
	}
	dst, err := Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	dst.CreateSession("other", "192.0.2.9", nil, time.Now()) // IDs must not collide
	nid, err := dst.ImportSession(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if nid == id {
		t.Fatalf("expected new id, got %d", nid)
	}
	ss, _ := dst.Samples(nid)
	if len(ss) != 2 || !ss[0].At.Equal(t0) || ss[0].RTT != 12345*time.Microsecond || ss[1].RTT >= 0 {
		t.Fatalf("samples: %+v", ss)
	}
	info, _ := dst.Session(nid)
	if info.Target != "example.org" || info.EndedAt == 0 || !bytes.Contains([]byte(info.Note), []byte("Testnotiz")) {
		t.Fatalf("session: %+v", info)
	}
	evs, _ := dst.Events(nid)
	ins, _ := dst.Incidents(nid)
	os, _ := dst.Outages(nid)
	if len(evs) != 1 || len(ins) != 1 || ins[0].Class != "isp" || len(os) != 1 {
		t.Fatalf("events %d incidents %d outages %d", len(evs), len(ins), len(os))
	}

	size := int64(buf.Len())
	if _, err := dst.ImportSession(bytes.NewReader(buf.Bytes()), size); err == nil || !strings.Contains(err.Error(), "schon als") {
		t.Fatalf("duplicate import: %v", err)
	}
	// Changed or missing content is rejected and leaves nothing behind.
	for name, change := range map[string]func(string, []byte) []byte{
		"changed": func(n string, b []byte) []byte {
			if n == "sample.jsonl" {
				return bytes.Replace(b, []byte("12345"), []byte("99999"), 1)
			}
			return b
		},
		"missing": func(n string, b []byte) []byte {
			if n == "incident.jsonl" {
				return nil
			}
			return b
		},
		"no checksum": func(n string, b []byte) []byte {
			if n == "manifest.json" {
				b = bytes.Replace(b, []byte(`"incident.jsonl"`), []byte(`"x"`), 1)
				return bytes.Replace(b, []byte("192.0.2.1"), []byte("192.0.2.2"), 1)
			}
			return b
		},
	} {
		bad := rezip(t, buf.Bytes(), change)
		if _, err := dst.ImportSession(bytes.NewReader(bad), int64(len(bad))); err == nil || strings.Contains(err.Error(), "schon als") {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if l, _ := dst.Sessions(); len(l) != 2 {
		t.Fatalf("sessions left behind: %d", len(l))
	}
}

func rezip(t *testing.T, b []byte, change func(string, []byte) []byte) []byte {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, f := range zr.File {
		r, _ := f.Open()
		c, _ := io.ReadAll(r)
		if c = change(f.Name, c); c != nil {
			w, _ := zw.Create(f.Name)
			w.Write(c)
		}
	}
	zw.Close()
	return out.Bytes()
}
