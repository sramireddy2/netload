package telemetry

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordsAreOneJSONObjectPerLine(t *testing.T) {
	var out bytes.Buffer
	w := New(&out)
	added := int64(1500)
	w.Write(Header{Type: "header", Version: FormatVersion, Config: Config{RemoteName: "a.bin", Pacing: "user"}})
	w.Write(TCP{Type: "tcp", TNs: 20_000_000, Fresh: true, RTTUs: 20400})
	w.Write(Probe{Type: "probe", TNs: 21_000_000, Seq: 3, RTTUs: 20100})
	w.Write(Probe{Type: "probe", TNs: 22_000_000, Seq: 4, Lost: true})
	w.Write(Estimate{Type: "est", TNs: 23_000_000, TCP: Signal{AddedUs: &added}})
	w.Write(End{Type: "end", TNs: 24_000_000, ProbesSent: 5})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	var types []string
	scanner := bufio.NewScanner(&out)
	for scanner.Scan() {
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("line %q is not JSON: %v", scanner.Text(), err)
		}
		types = append(types, line["type"].(string))
		switch line["type"] {
		case "est":
			tcp := line["tcp"].(map[string]any)
			if tcp["added_us"].(float64) != 1500 {
				t.Errorf("est.tcp.added_us = %v, want 1500", tcp["added_us"])
			}
			probe := line["probe"].(map[string]any)
			if v, present := probe["added_us"]; !present || v != nil {
				t.Errorf("est.probe.added_us = %v (present %v), want an explicit null", v, present)
			}
		case "probe":
			if line["seq"].(float64) == 4 && line["lost"] != true {
				t.Errorf("lost probe not marked: %v", line)
			}
		}
	}
	want := []string{"header", "tcp", "probe", "probe", "est", "end"}
	if len(types) != len(want) {
		t.Fatalf("read %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("read %v, want %v", types, want)
		}
	}
}

func TestNilWriterDiscards(t *testing.T) {
	var w *Writer
	w.Write(End{Type: "end"})
	w.Flush()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCreateWritesAndReplacesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.jsonl")
	if err := os.WriteFile(path, []byte("old contents that are longer than the new ones\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(End{Type: "end", TNs: 7})
	w.Flush()
	// Flush does not wait; the record reaches the file shortly afterwards.
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _ := os.ReadFile(path)
		if bytes.Contains(got, []byte(`"t_ns":7`)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("5 s after Flush the file holds %q", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(got, []byte("old contents")) || bytes.Count(got, []byte("\n")) != 1 {
		t.Fatalf("file holds %q, want exactly one new line", got)
	}
	if _, err := Create(filepath.Join(t.TempDir(), "missing", "run.jsonl")); err == nil {
		t.Fatal("Create succeeded in a directory that does not exist")
	}
}

type failingWriter struct{ err error }

func (f failingWriter) Write(p []byte) (int, error) { return 0, f.err }

func TestFirstErrorIsReported(t *testing.T) {
	boom := errors.New("disk full")
	w := New(failingWriter{boom})
	w.Write(End{Type: "end"})
	w.Flush()
	w.Write(End{Type: "end"})
	if err := w.Close(); !errors.Is(err, boom) {
		t.Fatalf("Close returned %v, want the write error", err)
	}
}

func TestConcurrentWritesStayWholeLines(t *testing.T) {
	var out bytes.Buffer
	w := New(&out)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				w.Write(Probe{Type: "probe", TNs: int64(i), Seq: uint64(i), RTTUs: 123})
			}
		}()
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	if len(lines) != 4000 {
		t.Fatalf("%d lines, want 4000", len(lines))
	}
	for _, line := range lines {
		var p Probe
		if err := json.Unmarshal(line, &p); err != nil || p.Type != "probe" {
			t.Fatalf("damaged line %q: %v", line, err)
		}
	}
}

// gatedWriter blocks every write until its gate is closed.
type gatedWriter struct{ gate chan struct{} }

func (g gatedWriter) Write(p []byte) (int, error) {
	<-g.gate
	return len(p), nil
}

// A file that stalls must not stall the code taking measurements: Write
// returns at once, and what cannot be queued is counted and reported.
func TestStalledFileNeverBlocksWrite(t *testing.T) {
	gate := make(chan struct{})
	w := New(gatedWriter{gate})

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		// The first record is larger than the 64 KB buffer, so it blocks the
		// background goroutine in the stalled file while the queue fills.
		w.Write(Header{Type: "header", Config: Config{RemoteName: strings.Repeat("x", 100_000)}})
		for i := 0; i < queueLen+500; i++ {
			w.Write(End{Type: "end", TNs: int64(i)})
		}
	}()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("Write blocked on a stalled file")
	}

	close(gate)
	err := w.Close()
	if err == nil || !strings.Contains(err.Error(), "dropped") {
		t.Fatalf("Close returned %v, want a report of dropped records", err)
	}
	if again := w.Close(); again == nil || again.Error() != err.Error() {
		t.Fatalf("second Close returned %v, want the same %v", again, err)
	}
	w.Write(End{Type: "end"}) // after Close: ignored, must not panic
}
