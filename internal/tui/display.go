package tui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"netload/internal/console"
	"netload/internal/transfer"
)

// Mode is how a transfer is shown while it runs.
type Mode string

const (
	// ModeDash redraws a panel in place. It needs a terminal.
	ModeDash Mode = "dash"
	// ModePlain prints a line every few seconds: for a log.
	ModePlain Mode = "plain"
	// ModeNone shows nothing until the transfer ends.
	ModeNone Mode = "none"
	// ModeAuto is the dashboard on a terminal and nothing anywhere else, so
	// that scripts see what they always saw.
	ModeAuto Mode = "auto"
)

// ParseMode reads a --progress value.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case ModeAuto, ModeDash, ModePlain, ModeNone:
		return m, nil
	}
	return "", fmt.Errorf("progress %q: must be auto, dash, plain or none", s)
}

// Display shows a transfer. Its methods may be called from any goroutine.
type Display interface {
	Status(transfer.Status)
	Event(transfer.Event)
	// Close removes whatever is on screen, leaving the terminal as it was.
	Close()
}

// How often the plain display prints where the transfer stands.
const plainInterval = 5 * time.Second

// New returns the display for a mode, drawing on out, or nil for no
// display. title names the transfer.
func New(mode Mode, out *os.File, title string) Display {
	if mode == ModeAuto {
		mode = ModeNone
		if console.IsTerminal(out) && console.EnableANSI(out) {
			mode = ModeDash
		}
	}
	switch mode {
	case ModeDash:
		console.EnableANSI(out)
		return &dash{out: out, width: func() int { return console.Width(out, 80) }, now: time.Now, m: model{title: title}}
	case ModePlain:
		return &plain{out: out, now: time.Now, m: model{title: title}}
	}
	return nil
}

// dash is the panel redrawn in place.
type dash struct {
	out   io.Writer
	width func() int
	now   func() time.Time

	mu     sync.Mutex
	m      model
	drawn  bool
	closed bool
}

func (d *dash) Status(st transfer.Status) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.m.observe(st, d.now())
	d.draw()
}

func (d *dash) Event(e transfer.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.m.note(e)
	d.draw()
}

// draw writes the panel over the previous one, in a single write so that it
// never shows half drawn.
func (d *dash) draw() {
	if d.closed {
		return
	}
	var frame bytes.Buffer
	if d.drawn {
		fmt.Fprintf(&frame, "\x1b[%dA", panelLines) // back up to the panel's first line
	} else {
		frame.WriteString("\x1b[?25l") // hide the cursor
	}
	for _, line := range d.m.render(d.width(), d.now()) {
		frame.WriteString("\r\x1b[2K") // clear the line
		frame.WriteString(line)
		frame.WriteString("\n")
	}
	d.drawn = true
	d.out.Write(frame.Bytes())
}

func (d *dash) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.closed = true
	if d.drawn {
		// Up to the panel's first line, clear from there down, cursor back.
		fmt.Fprintf(d.out, "\x1b[%dA\r\x1b[J\x1b[?25h", panelLines)
	}
}

// plain prints lines and never goes back.
type plain struct {
	out io.Writer
	now func() time.Time

	mu      sync.Mutex
	m       model
	printed time.Time
	closed  bool
}

func (p *plain) Status(st transfer.Status) {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := !p.m.seen || p.m.status.Phase != st.Phase
	now := p.now()
	p.m.observe(st, now)
	if p.closed || (!changed && now.Sub(p.printed) < plainInterval) {
		return
	}
	p.printed = now
	fmt.Fprintf(p.out, "%s  %s\n", now.Format("15:04:05"), p.m.summary(now))
}

func (p *plain) Event(e transfer.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || e.Routine {
		return
	}
	fmt.Fprintf(p.out, "%s  %s\n", e.At.Format("15:04:05"), e.Text)
}

func (p *plain) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}
