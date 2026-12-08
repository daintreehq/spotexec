// Package ui renders lifecycle telemetry: an erasable spinner plus a dim
// footer for humans at a terminal; plain, sparse lines when stderr isn't a
// terminal (agents, CI, pipes); or NDJSON events with --json,
// SPOTEXEC_JSON=1 or SPOTEXEC_AGENT=1. Command stdout/stderr always pass
// through untouched.
package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// Mode selects the reporter style.
type Mode int

const (
	ModeAuto Mode = iota
	ModeJSON
	ModePretty
	ModeQuiet
	ModePlain
)

// Reporter is the telemetry sink.
type Reporter interface {
	// Event records a lifecycle event (always emitted in JSON mode).
	Event(name string, fields map[string]any)
	// Status shows transient progress (pretty mode only).
	Status(format string, args ...any)
	// Clear erases transient progress before command output.
	Clear()
	// Warn prints a warning in either mode.
	Warn(code, format string, args ...any)
	// Done prints the final footer in pretty mode.
	Done(summary string, ok bool)
	// PartDone reports one finished part of a larger run (a task of a
	// parallel task) without ending the output; JSON and quiet modes leave
	// it to the events.
	PartDone(summary string, ok bool)
	// IsJSON reports agent mode.
	IsJSON() bool
}

// IsTerminal reports whether f is a terminal.
func IsTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// New picks a reporter. eventsFile, when set, receives NDJSON in addition.
func New(mode Mode, w *os.File, eventsFile string) (Reporter, error) {
	var extra io.Writer
	if eventsFile != "" {
		f, err := os.OpenFile(eventsFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, err
		}
		extra = f
	}
	if mode == ModeAuto {
		switch {
		case os.Getenv("SPOTEXEC_AGENT") == "1":
			mode = ModeJSON
		case IsTerminal(w):
			mode = ModePretty
		default:
			mode = ModePlain
		}
	}
	switch mode {
	case ModePlain:
		return &plainReporter{w: w, extra: extra}, nil
	case ModeJSON:
		return &jsonReporter{w: w, extra: extra}, nil
	case ModeQuiet:
		return &quietReporter{&plainReporter{w: w, extra: extra}}, nil
	}
	p := &prettyReporter{w: w, extra: extra}
	return p, nil
}

type jsonReporter struct {
	mu    sync.Mutex
	w     io.Writer
	extra io.Writer
}

func (j *jsonReporter) Event(name string, fields map[string]any) {
	b := eventLine(name, fields)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.w.Write(b)
	if j.extra != nil {
		j.extra.Write(b)
	}
}

func (j *jsonReporter) Status(string, ...any) {}
func (j *jsonReporter) Clear()                {}
func (j *jsonReporter) Done(string, bool)     {}
func (j *jsonReporter) PartDone(string, bool) {}
func (j *jsonReporter) IsJSON() bool          { return true }
func (j *jsonReporter) Warn(code, format string, args ...any) {
	j.WarnFields(code, nil, format, args...)
}

func (j *jsonReporter) WarnFields(code string, fields map[string]any, format string, args ...any) {
	j.Event("warning", warningFields(code, fmt.Sprintf(format, args...), fields))
}

// FieldWarner is a Reporter whose warning events can carry fields beyond
// their code and message. Every reporter here is one, and so must be
// anything wrapping one (forwarding through WarnFields).
type FieldWarner interface {
	WarnFields(code string, fields map[string]any, format string, args ...any)
}

// WarnFields warns on rep with fields added to the warning event (as
// "contended": true on a TIMEOUT); a reporter that can't carry them warns
// without them.
func WarnFields(rep Reporter, code string, fields map[string]any, format string, args ...any) {
	if w, ok := rep.(FieldWarner); ok {
		w.WarnFields(code, fields, format, args...)
		return
	}
	rep.Warn(code, format, args...)
}

// warningFields is a warning event's fields: code and message, then any
// others (which never replace those two).
func warningFields(code, msg string, fields map[string]any) map[string]any {
	m := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		m[k] = v
	}
	m["code"], m["message"] = code, msg
	return m
}

// EventsFormat is the format version of the NDJSON events, which every
// event carries as format_version. Within a version, fields are only
// added: renaming, removing or retyping one bumps it.
const EventsFormat = 1

// eventLine is one NDJSON event line: "event" and "format_version" first,
// then the fields in key order. A field named either is dropped, so no
// caller can misstate the event or its format.
func eventLine(name string, fields map[string]any) []byte {
	b, _ := json.Marshal(ordered{name, fields})
	return append(b, '\n')
}

type ordered struct {
	name string
	m    map[string]any
}

func (o ordered) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"event":`)
	n, _ := json.Marshal(o.name)
	b.Write(n)
	fmt.Fprintf(&b, `,"format_version":%d`, EventsFormat)
	keys := make([]string, 0, len(o.m))
	for k := range o.m {
		if k != "event" && k != "format_version" {
			keys = append(keys, k)
		}
	}
	sortStrings(keys)
	for _, k := range keys {
		kb, _ := json.Marshal(k)
		vb, err := json.Marshal(o.m[k])
		if err != nil {
			return nil, err
		}
		b.WriteByte(',')
		b.Write(kb)
		b.WriteByte(':')
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

type prettyReporter struct {
	mu      sync.Mutex
	w       io.Writer
	extra   io.Writer
	line    string
	shown   bool
	stopped bool
	frame   int
	ticker  *time.Ticker
	stop    chan struct{}
}

var spin = []string{"◐", "◓", "◑", "◒"}

const (
	dim   = "\x1b[2m"
	reset = "\x1b[0m"
	yel   = "\x1b[33m"
	red   = "\x1b[31m"
	grn   = "\x1b[32m"
)

func (p *prettyReporter) Event(name string, fields map[string]any) {
	if p.extra != nil {
		b := eventLine(name, fields)
		p.mu.Lock()
		p.extra.Write(b)
		p.mu.Unlock()
	}
}

func (p *prettyReporter) Status(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.line = fmt.Sprintf(format, args...)
	if p.ticker == nil {
		p.ticker = time.NewTicker(120 * time.Millisecond)
		p.stop = make(chan struct{})
		go func(t *time.Ticker, stop chan struct{}) {
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					p.mu.Lock()
					if !p.stopped && p.line != "" {
						p.frame++
						p.draw()
					}
					p.mu.Unlock()
				}
			}
		}(p.ticker, p.stop)
	}
	p.draw()
}

func (p *prettyReporter) draw() {
	fmt.Fprintf(p.w, "\r\x1b[2K%s %s%s%s", spin[p.frame%len(spin)], dim, truncate(p.line, termWidth()-4), reset)
	p.shown = true
}

func (p *prettyReporter) Clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clearLocked()
}

func (p *prettyReporter) clearLocked() {
	if p.shown {
		fmt.Fprint(p.w, "\r\x1b[2K")
		p.shown = false
	}
	if p.ticker != nil {
		p.ticker.Stop()
		close(p.stop)
		p.ticker = nil
	}
	p.line = ""
}

func (p *prettyReporter) Warn(code, format string, args ...any) {
	p.WarnFields(code, nil, format, args...)
}

func (p *prettyReporter) WarnFields(code string, fields map[string]any, format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	line := p.line
	p.clearLocked()
	fmt.Fprintf(p.w, "%s! %s%s\n", yel, fmt.Sprintf(format, args...), reset)
	if line != "" && !p.stopped {
		p.mu.Unlock()
		p.Status("%s", line)
		p.mu.Lock()
	}
	if p.extra != nil {
		p.extra.Write(eventLine("warning", warningFields(code, fmt.Sprintf(format, args...), fields)))
	}
}

func (p *prettyReporter) Done(summary string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clearLocked()
	p.stopped = true
	mark := grn + "●" + reset
	if !ok {
		mark = red + "●" + reset
	}
	fmt.Fprintf(p.w, "%s %s%s%s\n", mark, dim, summary, reset)
}

func (p *prettyReporter) PartDone(summary string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	line := p.line
	p.clearLocked()
	mark := grn + "✓" + reset
	if !ok {
		mark = red + "✗" + reset
	}
	fmt.Fprintf(p.w, "%s %s%s%s\n", mark, dim, summary, reset)
	if line != "" && !p.stopped {
		p.mu.Unlock()
		p.Status("%s", line)
		p.mu.Lock()
	}
}

func (p *prettyReporter) IsJSON() bool { return false }

func termWidth() int {
	if w, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && w > 20 {
		return w
	}
	return 100
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// ClearingWriter erases the spinner before the first byte of command output.
type ClearingWriter struct {
	W    io.Writer
	R    Reporter
	once sync.Once
}

func (c *ClearingWriter) Write(p []byte) (int, error) {
	c.once.Do(c.R.Clear)
	return c.W.Write(p)
}

// Bytes formats a byte count.
func Bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// Dur formats a duration compactly.
func Dur(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	s := d.Round(time.Second).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s") // 6m0s → 6m, but 6m50s stays
	}
	return s
}

// plainReporter is the default when stderr isn't a terminal. An agent reads
// everything on stderr, so it says little: warnings, a progress line only
// when a phase takes a while (booting, queueing, installing dependencies)
// and every 30s after that, and one summary line at the end. No colour, no
// carriage returns.
type plainReporter struct {
	mu      sync.Mutex
	w       io.Writer
	extra   io.Writer
	line    string
	key     string
	gen     int
	stopped bool
}

// plainDelay is how long a phase must last before it's mentioned.
var plainDelay = 3 * time.Second

// phaseKey identifies a phase regardless of the counters in its text
// ("queued 2nd 4.1s" and "queued 2nd 5.2s" are the same phase), and of any
// detail after DetailSep.
var digits = regexp.MustCompile(`[0-9][0-9.:]*`)

// DetailSep separates a status line from a detail that changes as the
// phase goes on (the latest line of a VM's bootstrap log): the spinner shows
// it, and plain mode's heartbeat prints the latest one without treating each
// change as a new phase.
const DetailSep = " — "

// ansi matches escape sequences: OSC (a title, a hyperlink) up to its BEL or
// ST terminator, CSI with any parameters, and two-byte escapes.
var ansi = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?|\x1b\[[0-?]*[ -/]*[@-~]|\x1b[@-Z\\-_]`)

// LogLine makes a line of someone else's log safe and short enough for a
// status line: the last \r rewrite only, no escape sequences or control
// characters, at most 100 characters.
func LogLine(s string) string {
	if i := strings.LastIndexAny(strings.TrimRight(s, "\r\n"), "\r\n"); i >= 0 {
		s = s[i+1:]
	}
	return truncate(strings.TrimSpace(cleanLine(s)), 100)
}

// CleanLines makes someone else's output safe to print as spotexec's own
// diagnostics: each line keeps only its last \r rewrite (a progress bar's
// final state), with no escape sequences or control characters.
func CleanLines(s string) []string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		if j := strings.LastIndexByte(l, '\r'); j >= 0 {
			l = l[j+1:]
		}
		lines[i] = strings.TrimRight(cleanLine(l), " ")
	}
	return lines
}

func cleanLine(s string) string {
	s = ansi.ReplaceAllString(s, "")
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			if r == '\t' {
				return ' '
			}
			return -1
		}
		return r
	}, s)
}

func (p *plainReporter) Event(name string, fields map[string]any) {
	if p.extra != nil {
		b := eventLine(name, fields)
		p.mu.Lock()
		p.extra.Write(b)
		p.mu.Unlock()
	}
}

func (p *plainReporter) Status(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if strings.Contains(line, " · running ") {
		// The command's own output says it's running: end the phase
		// before it, or the heartbeat repeats it (a sync's "synced 3
		// files in 2.1s") every 30s while the command runs.
		p.Clear()
		return
	}
	key, _, _ := strings.Cut(line, DetailSep)
	key = digits.ReplaceAllString(key, "#")
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.line = line
	if key == p.key {
		return // same phase: keep its timer
	}
	p.key = key
	p.gen++
	gen := p.gen
	var tick func(d time.Duration)
	tick = func(d time.Duration) {
		time.AfterFunc(d, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.gen != gen || p.stopped || p.line == "" {
				return
			}
			fmt.Fprintf(p.w, "sx: %s\n", p.line)
			tick(30 * time.Second)
		})
	}
	tick(plainDelay)
}

func (p *plainReporter) Clear() {
	p.mu.Lock()
	p.line, p.key = "", ""
	p.gen++
	p.mu.Unlock()
}

func (p *plainReporter) Warn(code, format string, args ...any) {
	p.WarnFields(code, nil, format, args...)
}

func (p *plainReporter) WarnFields(code string, fields map[string]any, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(p.w, "sx: warning: %s\n", msg)
	if p.extra != nil {
		p.extra.Write(eventLine("warning", warningFields(code, msg, fields)))
	}
}

func (p *plainReporter) Done(summary string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	p.gen++
	fmt.Fprintf(p.w, "sx: %s\n", summary)
}

func (p *plainReporter) PartDone(summary string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(p.w, "sx: %s\n", summary)
}

func (p *plainReporter) IsJSON() bool { return false }

// quietReporter (-q) drops progress and the summary but keeps warnings: a
// write-back conflict, a timeout or a local fallback is never silent.
type quietReporter struct{ *plainReporter }

func (quietReporter) Status(string, ...any) {}
func (quietReporter) Done(string, bool)     {}
func (quietReporter) PartDone(string, bool) {}
