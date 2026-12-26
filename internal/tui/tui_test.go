package tui

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"netload/internal/transfer"
)

var t0 = time.Date(2026, 12, 19, 12, 4, 0, 0, time.UTC)

// steady builds a model that has watched a healthy transfer for half a
// minute.
func steady() (*model, time.Time) {
	m := &model{title: "backup.tar → nas:backups/backup.tar"}
	st := transfer.Status{Phase: transfer.PhaseSending, Name: "backups/backup.tar", Total: 2_500_000_000,
		Attempt: 1, Adaptive: true, Budget: 15 * time.Millisecond, Control: "steady", HasDelay: true}
	now := t0
	for i := 0; i < 120; i++ {
		now = t0.Add(time.Duration(i) * 250 * time.Millisecond)
		st.Offset = 1_500_000_000 + int64(i)*572_000 // 18.3 Mbit/s
		st.RateBps = 18_300_000 - uint64(i%7)*200_000
		st.Added = time.Duration(8+i%5) * time.Millisecond
		m.observe(st, now)
	}
	m.note(transfer.Event{At: t0.Add(20 * time.Second), Text: "cut to 16.8 Mbit/s: added delay reached 11 ms", Routine: true})
	return m, now
}

func TestPanelIsAlwaysTheSameHeightAndFitsTheTerminal(t *testing.T) {
	m, now := steady()
	for _, width := range []int{20, 40, 60, 80, 120, 300} {
		lines := m.render(width, now)
		if len(lines) != panelLines {
			t.Fatalf("width %d: %d lines, want %d", width, len(lines), panelLines)
		}
		for _, line := range lines {
			if n := utf8.RuneCountInString(line); n > width-1 {
				t.Errorf("width %d: a line is %d columns wide: %q", width, n, line)
			}
			if strings.ContainsAny(line, "\n\r\x1b") {
				t.Errorf("width %d: a line holds a control character: %q", width, line)
			}
		}
	}
	// With no status yet, and with more events than there is room for.
	empty := &model{title: "x"}
	for i := 0; i < 10; i++ {
		empty.note(transfer.Event{At: t0, Text: "event"})
	}
	if got := len(empty.render(80, t0)); got != panelLines {
		t.Fatalf("an empty model drew %d lines", got)
	}
}

func TestPanelAtEightyColumns(t *testing.T) {
	m, now := steady()
	got := strings.Join(m.render(80, now), "\n")
	want := strings.Join([]string{
		"netload  backup.tar → nas:backups/backup.tar",
		"[█████████████████████░░░░░░░░░░░░░]  62%  1.57 GB of 2.50 GB  6m 47s left",
		"",
		"rate    18.3 Mbit/s    ██████████████████████████████  peak 18.3 Mbit/s",
		"delay   +12 of 15 ms   ▃▄▄▄▄▃▄▄▄▄▃▄▄▄▄▃▄▄▄▄▃▄▄▄▄▃▄▄▄▄  95% under 12 ms",
		"",
		"state   steady: as fast as the 15 ms budget allows",
		"",
		"12:04:20  cut to 16.8 Mbit/s: added delay reached 11 ms",
		"",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("the panel is\n%s\n\nwant\n%s", got, want)
	}
}

func TestStateInWords(t *testing.T) {
	base := transfer.Status{Total: 1000, Adaptive: true, Budget: 15 * time.Millisecond, Attempt: 1}
	for _, tc := range []struct {
		change func(*transfer.Status)
		want   string
	}{
		{func(s *transfer.Status) { s.Phase = transfer.PhaseConnecting }, "connecting"},
		{func(s *transfer.Status) { s.Phase, s.Attempt = transfer.PhaseConnecting, 3 }, "reconnecting"},
		{func(s *transfer.Status) { s.Phase = transfer.PhaseChecking }, "checking what the receiver already has"},
		{func(s *transfer.Status) { s.Phase = transfer.PhaseFinishing }, "verifying"},
		{func(s *transfer.Status) { s.Phase, s.Control = transfer.PhaseSending, "startup" }, "starting up"},
		{func(s *transfer.Status) {
			s.Phase, s.Control, s.RateBps, s.CeilingBps = transfer.PhaseSending, "startup", 30_000_000, 30_000_000
		}, "at the 30.0 Mbit/s ceiling you set"},
		{func(s *transfer.Status) { s.Phase, s.Control = transfer.PhaseSending, "silent" }, "nothing is getting through"},
		{func(s *transfer.Status) { s.Phase, s.Control = transfer.PhaseSending, "steady" }, "as fast as the 15 ms budget allows"},
		{func(s *transfer.Status) {
			s.Phase, s.Control, s.HasDelay, s.Added = transfer.PhaseSending, "steady", true, 40*time.Millisecond
		}, "backing off"},
		{func(s *transfer.Status) {
			s.Phase, s.Control, s.RateBps = transfer.PhaseSending, "holding", 8_700_000
		}, "other traffic on the link: holding 8.7 Mbit/s"},
		{func(s *transfer.Status) { s.Phase, s.Control, s.Limited = transfer.PhaseSending, "steady", true }, "would take more"},
		{func(s *transfer.Status) { s.Phase, s.Adaptive, s.RateBps = transfer.PhaseSending, false, 16_000_000 }, "fixed 16.0 Mbit/s"},
		{func(s *transfer.Status) { s.Phase, s.Adaptive = transfer.PhaseSending, false }, "without a rate limit"},
		{func(s *transfer.Status) {
			s.Phase, s.NextTry, s.GiveUp = transfer.PhaseReconnecting, t0.Add(1500*time.Millisecond), t0.Add(588*time.Second)
		}, "connection lost: next try in 2 s, giving up in 9m 48s"},
	} {
		st := base
		tc.change(&st)
		m := &model{status: st, seen: true}
		if got := m.state(t0); !strings.Contains(got, tc.want) {
			t.Errorf("state is %q, want it to contain %q", got, tc.want)
		}
	}
}

func TestReconnectingPanelShowsNoRateOrDelay(t *testing.T) {
	m, now := steady()
	st := m.status
	st.Phase, st.Attempt = transfer.PhaseReconnecting, 2
	st.NextTry, st.GiveUp = now.Add(2*time.Second), now.Add(9*time.Minute)
	m.observe(st, now)
	text := strings.Join(m.render(100, now), "\n")
	for _, want := range []string{"paused", "rate    0 bit/s", "no measurements", "connection lost"} {
		if !strings.Contains(text, want) {
			t.Errorf("the panel lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, " left") && !strings.Contains(text, "giving up") {
		t.Errorf("the panel still promises a time left:\n%s", text)
	}
}

func TestDashRedrawsInPlaceAndCleansUp(t *testing.T) {
	var out bytes.Buffer
	d := &dash{out: &out, width: func() int { return 80 }, now: func() time.Time { return t0 }, m: model{title: "x"}}
	d.Status(transfer.Status{Phase: transfer.PhaseConnecting, Total: 10})
	first := out.String()
	if !strings.HasPrefix(first, "\x1b[?25l") || strings.Count(first, "\n") != panelLines {
		t.Fatalf("the first frame is %q", first)
	}
	out.Reset()
	d.Event(transfer.Event{At: t0, Text: "something happened"})
	second := out.String()
	if !strings.HasPrefix(second, "\x1b[11A") || strings.Count(second, "\n") != panelLines || !strings.Contains(second, "something happened") {
		t.Fatalf("the second frame is %q", second)
	}
	out.Reset()
	d.Close()
	if got := out.String(); got != "\x1b[11A\r\x1b[J\x1b[?25h" {
		t.Fatalf("closing wrote %q", got)
	}
	out.Reset()
	d.Status(transfer.Status{Phase: transfer.PhaseSending})
	d.Close()
	if out.Len() != 0 {
		t.Fatalf("a closed dashboard wrote %q", out.String())
	}
}

func TestPlainPrintsLinesWithoutEscapeCodes(t *testing.T) {
	var out bytes.Buffer
	now := t0
	p := &plain{out: &out, now: func() time.Time { return now }, m: model{title: "x"}}
	st := transfer.Status{Phase: transfer.PhaseSending, Total: 1000, Offset: 100, Adaptive: true,
		Budget: 15 * time.Millisecond, RateBps: 18_300_000, HasDelay: true, Added: 9 * time.Millisecond, Control: "steady"}
	p.Status(st) // the first is printed
	now = now.Add(time.Second)
	p.Status(st) // too soon
	p.Event(transfer.Event{At: now, Text: "an ordinary cut", Routine: true})
	p.Event(transfer.Event{At: now, Text: "connection lost: timeout"})
	now = now.Add(5 * time.Second)
	st.Offset = 610
	p.Status(st)
	st.Phase = transfer.PhaseFinishing
	p.Status(st) // a new phase is printed at once
	p.Close()
	p.Status(st)

	got := out.String()
	want := "12:04:00   10%  100 B of 1 kB  18.3 Mbit/s  +9 ms  steady: as fast as the 15 ms budget allows\n" +
		"12:04:01  connection lost: timeout\n" +
		"12:04:06   61%  610 B of 1 kB  18.3 Mbit/s  +9 ms  steady: as fast as the 15 ms budget allows\n" +
		"12:04:06   61%  610 B of 1 kB  all sent: the receiver is verifying the file\n"
	if got != want {
		t.Fatalf("plain output is\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(got, "\x1b") {
		t.Fatal("plain output holds an escape code")
	}
}

func TestNoDisplayWhenNotATerminal(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if d := New(ModeAuto, file, "x"); d != nil {
		t.Fatalf("auto on a file gave %T, want no display", d)
	}
	if d := New(ModeNone, file, "x"); d != nil {
		t.Fatalf("none gave %T", d)
	}
	if _, ok := New(ModePlain, file, "x").(*plain); !ok {
		t.Fatal("plain did not give the plain display")
	}
	for _, bad := range []string{"", "fancy", "Dash"} {
		if _, err := ParseMode(bad); err == nil {
			t.Errorf("ParseMode(%q) succeeded", bad)
		}
	}
}
