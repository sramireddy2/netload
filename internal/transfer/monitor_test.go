package transfer

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"netload/internal/probe"
	"netload/internal/secure"
	"netload/internal/tcpinfo"
	"netload/internal/wire"
)

// readTelemetry returns a telemetry file's records, in order.
func readTelemetry(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var records []map[string]any
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var rec map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			t.Fatalf("telemetry line %q: %v", scanner.Text(), err)
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}

func tcpInfoWorks() bool {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return false
	}
	defer l.Close()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		return false
	}
	defer c.Close()
	_, err = tcpinfo.Read(c.(*net.TCPConn))
	return err == nil
}

// A paced send of about a second must come back with both signals measured
// and a telemetry file that tells the whole story in order.
func TestSendMeasuresDelayAndWritesTelemetry(t *testing.T) {
	addr, _ := startReceiver(t, false)
	src, _ := randomFile(t, 1<<20)
	log := filepath.Join(t.TempDir(), "run.jsonl")

	res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "m.bin",
		RateBps: 8_000_000, Measure: MeasureOptions{TelemetryPath: log, ProbeInterval: 10 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Warning != "" {
		t.Fatalf("warning: %s", res.Warning)
	}
	if res.Delay == nil || res.Delay.Probe == nil || res.Delay.Probes == nil {
		t.Fatalf("no probe measurements in the result: %+v", res.Delay)
	}
	if p := res.Delay.Probe; p.Estimates < 10 || p.BaselineMs <= 0 || p.AddedP50Ms < 0 ||
		p.AddedP95Ms < p.AddedP50Ms || p.AddedMaxMs < p.AddedP95Ms {
		t.Errorf("probe summary %+v is not plausible", p)
	}
	if st := res.Delay.Probes; st.Received < 20 || st.Sent < st.Received {
		t.Errorf("probe counts %+v after a one-second transfer at 100 probes per second", st)
	}
	if tcpInfoWorks() {
		if s := res.Delay.TCP; s == nil || s.Estimates < 10 || s.BaselineMs <= 0 {
			t.Errorf("TCP summary %+v is not plausible", s)
		}
	}

	records := readTelemetry(t, log)
	if len(records) < 4 {
		t.Fatalf("telemetry has only %d records", len(records))
	}
	header := records[0]
	if header["type"] != "header" || header["version"].(float64) != 3 || header["start_unix_ns"].(float64) <= 0 {
		t.Fatalf("first record is %v, want a header", header)
	}
	cfg := header["config"].(map[string]any)
	if cfg["remote_name"] != "m.bin" || cfg["bytes"].(float64) != 1<<20 || cfg["rate_cap_bps"].(float64) != 8_000_000 ||
		cfg["probing"] != true || cfg["probe_interval_ms"].(float64) != 10 || cfg["sample_interval_ms"].(float64) != 20 ||
		cfg["baseline_window_ms"].(float64) != 60000 || cfg["mss"].(float64) <= 0 {
		t.Errorf("header config %v does not describe the transfer", cfg)
	}
	if last := records[len(records)-1]; last["type"] != "end" || last["probes_received"].(float64) != float64(res.Delay.Probes.Received) {
		t.Errorf("last record is %v, want an end record matching the result", last)
	}

	counts := map[string]int{}
	lastT := map[string]float64{}
	validAdded := 0
	for _, rec := range records[1:] {
		kind := rec["type"].(string)
		counts[kind]++
		at := rec["t_ns"].(float64)
		if at < lastT[kind] {
			t.Fatalf("%s records go back in time: %v after %v", kind, at, lastT[kind])
		}
		lastT[kind] = at
		if kind == "est" {
			if added := rec["probe"].(map[string]any)["added_us"]; added != nil {
				validAdded++
				if added.(float64) < 0 {
					t.Fatalf("negative added delay in %v", rec)
				}
			}
		}
	}
	if counts["probe"] < 20 || counts["est"] < 20 || counts["end"] != 1 || counts["header"] != 0 {
		t.Errorf("record counts %v", counts)
	}
	if tcpInfoWorks() && counts["tcp"] < 20 {
		t.Errorf("only %d tcp records", counts["tcp"])
	}
	if validAdded != res.Delay.Probe.Estimates {
		t.Errorf("telemetry has %d probe estimates, the result says %d", validAdded, res.Delay.Probe.Estimates)
	}
}

func TestSendWithoutProbes(t *testing.T) {
	src, _ := randomFile(t, 200_000)
	cases := map[string]struct {
		responder bool
		opts      MeasureOptions
	}{
		"sender opts out":           {true, MeasureOptions{NoProbes: true}},
		"receiver has no responder": {false, MeasureOptions{}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			addr, _ := startReceiverWith(t, false, tc.responder)
			log := filepath.Join(t.TempDir(), "run.jsonl")
			tc.opts.TelemetryPath = log
			res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src,
				RemoteName: "n.bin", RateBps: 4_000_000, Measure: tc.opts})
			if err != nil {
				t.Fatal(err)
			}
			if res.Delay == nil || res.Delay.Probe != nil || res.Delay.Probes != nil {
				t.Fatalf("probe results without probing: %+v", res.Delay)
			}
			records := readTelemetry(t, log)
			if records[0]["config"].(map[string]any)["probing"] != false {
				t.Error("header says probing was on")
			}
			for _, rec := range records {
				if rec["type"] == "probe" {
					t.Fatalf("probe record without probing: %v", rec)
				}
			}
		})
	}
}

// A telemetry path that cannot be written must stop the send before anything
// reaches the receiver.
func TestBadTelemetryPathFailsBeforeConnecting(t *testing.T) {
	addr, root := startReceiver(t, false)
	src, _ := randomFile(t, 1000)
	_, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "t.bin",
		Measure: MeasureOptions{TelemetryPath: filepath.Join(t.TempDir(), "no-such-dir", "run.jsonl")}})
	if err == nil {
		t.Fatal("Send succeeded with an unwritable telemetry path")
	}
	time.Sleep(50 * time.Millisecond)
	if exists(filepath.Join(root, "t.bin")) || exists(filepath.Join(root, "t.bin"+PartialSuffix)) {
		t.Fatal("the receiver was contacted despite the bad telemetry path")
	}
}

// probesAnswered runs a prober against the session for a moment and reports
// how many replies came back.
func probesAnswered(t *testing.T, addr string, session probe.Session, key probe.Key) uint64 {
	t.Helper()
	var mu sync.Mutex
	start := time.Now()
	p, err := probe.Start(addr, session, key, 5*time.Millisecond,
		func() time.Duration { return time.Since(start) },
		func(probe.Result) { mu.Lock(); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	return p.Stop().Received
}

// The probe session is handed out only to a sender that proved it holds the
// token, answers only that connection's key, and stops working when its
// transfer ends.
func TestProbeSessionLivesOnlyAsLongAsItsTransfer(t *testing.T) {
	addr, _ := startReceiver(t, false)
	host, _, _ := net.SplitHostPort(addr)

	// Wrong token: turned away before a word is exchanged, so no session.
	if _, err := dialRawAs(t, addr, "wrong"); !errors.Is(err, secure.ErrRefused) {
		t.Fatalf("wrong token got %v, want the receiver's refusal", err)
	}

	// Right token: ACCEPT carries a session and a port.
	c := dialRaw(t, addr)
	if err := wire.WriteControl(c.conn, wire.TypeHello,
		wire.Hello{Version: wire.Version, Name: "x.bin", Size: 10}); err != nil {
		t.Fatal(err)
	}
	frame, err := c.frames.Next()
	if err != nil {
		t.Fatal(err)
	}
	var accept wire.Accept
	if err := frame.Control(wire.TypeAccept, &accept); err != nil {
		t.Fatal(err)
	}
	session, err := probe.ParseSession(accept.ProbeSession)
	if err != nil || accept.ProbePort <= 0 {
		t.Fatalf("ACCEPT %+v carries no usable probe session", accept)
	}
	probeAddr := net.JoinHostPort(host, strconv.Itoa(accept.ProbePort))

	// The session ID crosses the network in every probe, where anyone on
	// the path can read it. Without the connection's key it is no use.
	if got := probesAnswered(t, probeAddr, session, probe.Key{1, 2, 3}); got != 0 {
		t.Fatalf("%d probes answered for a key that is not the connection's", got)
	}
	// Another authenticated connection has a key of its own, which does
	// not open this session either.
	stranger := dialRaw(t, addr)
	if got := probesAnswered(t, probeAddr, session, stranger.key); got != 0 {
		t.Fatalf("%d probes answered for another connection's key", got)
	}

	// A different session ID is never answered, even while a transfer is open.
	other, _ := probe.NewSession()
	if got := probesAnswered(t, probeAddr, other, c.key); got != 0 {
		t.Fatalf("%d probes answered for a session the receiver never issued", got)
	}

	if got := probesAnswered(t, probeAddr, session, c.key); got == 0 {
		t.Fatal("no probes answered while the transfer was open")
	}

	// A session ends with its transfer. (Shown on a second transfer whose
	// probes have not been used: each sequence number is answered once, so
	// the first one's would go unanswered now whatever happened.)
	b := dialRaw(t, addr)
	second, err := b.offer(wire.Hello{Version: wire.Version, Name: "y.bin", Size: 10, Transfer: "b"})
	if err != nil {
		t.Fatal(err)
	}
	ended, err := probe.ParseSession(second.ProbeSession)
	if err != nil {
		t.Fatal(err)
	}
	b.conn.Close()
	// The receiver has let go of the file, and before that of the session,
	// once someone else is allowed to send to the same name.
	eventually(t, "the receiver to finish with the closed transfer", func() bool {
		_, err := dialRaw(t, addr).offer(wire.Hello{Version: wire.Version, Name: "y.bin", Size: 10, Transfer: "c"})
		return err == nil
	})
	if got := probesAnswered(t, probeAddr, ended, b.key); got != 0 {
		t.Fatalf("%d probes answered for a transfer that has ended", got)
	}
}
