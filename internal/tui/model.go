// Package tui shows a transfer while it runs: a small panel redrawn in
// place on a terminal (the dashboard), or a line every few seconds
// anywhere else.
//
// It only displays. Everything it shows comes from the Status and Event
// values the transfer hands out; it asks the transfer nothing and changes
// nothing.
package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"netload/internal/transfer"
)

const (
	// The panel is always this many lines, so that redrawing it never moves
	// what is above it.
	panelLines = 11
	eventLines = 3

	historySeconds = 60
	// The time left is worked out from the progress of this long.
	etaWindow = 10 * time.Second

	sparks = "▁▂▃▄▅▆▇█"
)

// second is what was seen during one second.
type second struct {
	at       int64 // Unix seconds
	rateBps  uint64
	addedMs  float64
	hasDelay bool
}

type progressPoint struct {
	at     time.Time
	offset int64
}

type delayPoint struct {
	at time.Time
	ms float64
}

// model is everything the panel is drawn from.
type model struct {
	title  string
	status transfer.Status
	seen   bool

	history  []second        // the last historySeconds seconds that had a status
	progress []progressPoint // the last etaWindow
	delays   []delayPoint    // the last historySeconds
	events   []transfer.Event
}

// throughput is the file bits per second over the last few seconds.
func (m *model) throughput() float64 {
	if len(m.progress) < 2 {
		return 0
	}
	first, last := m.progress[0], m.progress[len(m.progress)-1]
	span := last.at.Sub(first.at).Seconds()
	if span < 0.5 || last.offset <= first.offset {
		return 0
	}
	return float64(last.offset-first.offset) * 8 / span
}

// observe takes in one status.
func (m *model) observe(st transfer.Status, now time.Time) {
	if m.seen && st.Phase != transfer.PhaseSending && m.status.Phase == transfer.PhaseSending {
		m.progress = m.progress[:0] // the pace of a lost connection says nothing about the next
	}
	m.status, m.seen = st, true
	if st.Phase != transfer.PhaseSending {
		return
	}
	m.progress = append(m.progress, progressPoint{now, st.Offset})
	for len(m.progress) > 2 && now.Sub(m.progress[0].at) > etaWindow {
		m.progress = m.progress[1:]
	}

	// An adapting transfer is shown by the rate it allows itself; a fixed
	// one, which allows itself anything, by what it achieves.
	rate := st.RateBps
	if !st.Adaptive {
		rate = uint64(m.throughput())
	}
	at := now.Unix()
	if n := len(m.history); n == 0 || m.history[n-1].at != at {
		m.history = append(m.history, second{at: at})
	}
	cur := &m.history[len(m.history)-1]
	cur.rateBps = rate
	if st.HasDelay {
		added := max(st.Added.Seconds()*1e3, 0)
		cur.addedMs, cur.hasDelay = max(cur.addedMs, added), true
		m.delays = append(m.delays, delayPoint{now, added})
	}
	for len(m.history) > 0 && at-m.history[0].at >= historySeconds {
		m.history = m.history[1:]
	}
	for len(m.delays) > 0 && now.Sub(m.delays[0].at) > historySeconds*time.Second {
		m.delays = m.delays[1:]
	}
}

func (m *model) note(e transfer.Event) {
	m.events = append(m.events, e)
	if len(m.events) > eventLines {
		m.events = m.events[len(m.events)-eventLines:]
	}
}

// spark draws the last columns seconds up to now, one character a second,
// scaled so that top is full height. value says what to draw for a second,
// or that there is nothing to draw.
func (m *model) spark(columns int, now time.Time, top float64, value func(second) (float64, bool)) string {
	levels := []rune(sparks)
	out := make([]rune, columns)
	for i := range out {
		out[i] = ' '
	}
	end := now.Unix()
	for _, s := range m.history {
		col := columns - 1 - int(end-s.at)
		if col < 0 || col >= columns {
			continue
		}
		v, ok := value(s)
		if !ok {
			continue
		}
		level := 0
		if top > 0 {
			level = int(v / top * float64(len(levels)))
		}
		out[col] = levels[min(max(level, 0), len(levels)-1)]
	}
	return string(out)
}

func clamp(v, low, high int) int { return min(max(v, low), high) }

// left writes how long is left, compactly.
func left(d time.Duration) string {
	s := int(d.Seconds() + 0.5)
	switch {
	case s >= 3600:
		return fmt.Sprintf("%dh %02dm", s/3600, s%3600/60)
	case s >= 60:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

func percent(st transfer.Status) int {
	if st.Total <= 0 {
		return 100
	}
	return int(float64(st.Offset) / float64(st.Total) * 100)
}

// state says in a sentence what the transfer is doing.
func (m *model) state(now time.Time) string {
	st := m.status
	switch st.Phase {
	case transfer.PhaseConnecting:
		if st.Attempt > 1 {
			return "reconnecting"
		}
		return "connecting"
	case transfer.PhaseChecking:
		return "checking what the receiver already has against this file"
	case transfer.PhaseFinishing:
		return "all sent: the receiver is verifying the file"
	case transfer.PhaseReconnecting:
		text := "connection lost"
		if wait := st.NextTry.Sub(now); wait > 0 {
			text += fmt.Sprintf(": next try in %d s", int(wait.Seconds())+1)
		} else {
			text += ": trying again"
		}
		if !st.GiveUp.IsZero() {
			text += ", giving up in " + left(st.GiveUp.Sub(now))
		}
		return text
	}
	if !st.Adaptive {
		if st.RateBps > 0 {
			return "sending at a fixed " + transfer.FormatRate(st.RateBps)
		}
		return "sending without a rate limit"
	}
	budget := fmt.Sprintf("%.0f ms", st.Budget.Seconds()*1e3)
	switch {
	case st.Control == "silent":
		return "nothing is getting through: waiting for the path to come back"
	case st.Control == "holding":
		return fmt.Sprintf("other traffic on the link: holding %s until it eases", transfer.FormatRate(st.RateBps))
	case st.HasDelay && st.Added > st.Budget:
		return "backing off: the added delay is over the " + budget + " budget"
	case st.CeilingBps > 0 && st.RateBps >= st.CeilingBps:
		return "at the " + transfer.FormatRate(st.CeilingBps) + " ceiling you set, within the " + budget + " budget"
	case st.Control == "startup":
		return "starting up: doubling the rate until the link pushes back"
	case st.Limited:
		return "steady: the link would take more than is being sent"
	default:
		return "steady: as fast as the " + budget + " budget allows"
	}
}

// render draws the panel for a terminal width columns wide: always
// panelLines lines, none wider than the terminal.
func (m *model) render(width int, now time.Time) []string {
	width = max(width, 20)
	st := m.status
	lines := make([]string, 0, panelLines)

	lines = append(lines, "netload  "+m.title)

	// Progress.
	cells := clamp(width-46, 10, 40)
	filled := 0
	if st.Total > 0 {
		filled = clamp(int(float64(st.Offset)/float64(st.Total)*float64(cells)), 0, cells)
	} else if m.seen {
		filled = cells
	}
	progress := fmt.Sprintf("[%s%s] %3d%%  %s of %s", strings.Repeat("█", filled), strings.Repeat("░", cells-filled),
		percent(st), transfer.FormatBytes(st.Offset), transfer.FormatBytes(st.Total))
	switch {
	case st.Phase == transfer.PhaseSending:
		if pace := m.throughput(); pace > 0 {
			remaining := float64(st.Total-st.Offset) * 8 / pace
			progress += "  " + left(time.Duration(remaining*float64(time.Second))) + " left"
		}
	case st.Phase == transfer.PhaseReconnecting:
		progress += "  paused"
	}
	lines = append(lines, progress, "")

	// Rate and delay, each with the last minute beside it.
	columns := clamp(width-48, 8, 40)
	var peak uint64
	for _, s := range m.history {
		peak = max(peak, s.rateBps)
	}
	sending := st.Phase == transfer.PhaseSending
	rateNow := st.RateBps
	if !st.Adaptive {
		rateNow = uint64(m.throughput())
	}
	if !sending {
		rateNow = 0
	}
	rate := fmt.Sprintf("rate    %-12s %s", transfer.FormatRate(rateNow),
		m.spark(columns, now, float64(peak), func(s second) (float64, bool) { return float64(s.rateBps), true }))
	if peak > 0 {
		rate += "  peak " + transfer.FormatRate(peak)
	}
	lines = append(lines, rate)

	budgetMs := st.Budget.Seconds() * 1e3
	switch {
	case !st.Adaptive:
		lines = append(lines, "delay   not measured for display at a fixed rate")
	case sending && st.HasDelay:
		top := 2 * budgetMs
		for _, s := range m.history {
			top = max(top, s.addedMs)
		}
		delay := fmt.Sprintf("delay   %-12s %s", fmt.Sprintf("+%.0f of %.0f ms", max(st.Added.Seconds()*1e3, 0), budgetMs),
			m.spark(columns, now, top, func(s second) (float64, bool) { return s.addedMs, s.hasDelay }))
		if len(m.delays) >= 20 {
			sorted := make([]float64, len(m.delays))
			for i, d := range m.delays {
				sorted[i] = d.ms
			}
			sort.Float64s(sorted)
			delay += fmt.Sprintf("  95%% under %.0f ms", sorted[min(len(sorted)-1, len(sorted)*95/100)])
		}
		lines = append(lines, delay)
	case sending:
		lines = append(lines, "delay   waiting for the first measurements")
	default:
		lines = append(lines, "delay   no measurements: not sending")
	}
	lines = append(lines, "")

	lines = append(lines, "state   "+m.state(now), "")

	for _, e := range m.events {
		lines = append(lines, e.At.Format("15:04:05")+"  "+e.Text)
	}
	for len(lines) < panelLines {
		lines = append(lines, "")
	}

	// Nothing may reach the last column: a line that wraps would push the
	// panel down and the next redraw would start in the wrong place.
	for i, line := range lines {
		if runes := []rune(line); len(runes) > width-1 {
			lines[i] = string(runes[:width-1])
		}
	}
	return lines
}

// summary is one line saying where the transfer stands, for a display that
// cannot redraw.
func (m *model) summary(now time.Time) string {
	st := m.status
	text := fmt.Sprintf("%3d%%  %s of %s", percent(st), transfer.FormatBytes(st.Offset), transfer.FormatBytes(st.Total))
	if st.Phase == transfer.PhaseSending {
		if st.Adaptive {
			text += "  " + transfer.FormatRate(st.RateBps)
			if st.HasDelay {
				text += fmt.Sprintf("  +%.0f ms", max(st.Added.Seconds()*1e3, 0))
			}
		} else if pace := m.throughput(); pace > 0 {
			text += "  " + transfer.FormatRate(uint64(pace))
		}
	}
	return text + "  " + m.state(now)
}
