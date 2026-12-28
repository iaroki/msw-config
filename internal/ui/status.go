package ui

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Status keeps one line at the bottom of a terminal with a spinner, the running task and how long it has run.
// Output written through Writer appears above it. A nil *Status does nothing.
type Status struct {
	w     io.Writer
	color bool
	tick  time.Duration

	mu    sync.Mutex
	task  string
	since time.Time
	start time.Time
	frame int
	shown bool
	// partial is set while a line written through Writer is unfinished, such as a prompt or a progress bar.
	partial bool
	holds   int
	stop    chan struct{}
	done    chan struct{}
}

func NewStatus(w io.Writer, color bool) *Status {
	return &Status{w: w, color: color, tick: 100 * time.Millisecond}
}

// Begin starts the clock and the spinner; tasks show until End.
func (s *Status) Begin() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		return
	}
	s.start, s.task, s.partial = time.Now(), "", false
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	go s.loop(s.stop, s.done)
}

// End stops the spinner and clears the line.
func (s *Status) End() {
	if s == nil {
		return
	}
	s.mu.Lock()
	stop, done := s.stop, s.done
	s.stop, s.done = nil, nil
	s.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
	s.mu.Lock()
	defer s.mu.Unlock()
	s.task = ""
	s.erase()
}

// Task replaces the running task and restarts its timer; an empty task hides the line.
func (s *Status) Task(task string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.task, s.since = task, time.Now()
	if task == "" {
		s.erase()
		return
	}
	s.draw()
}

// Hold hides the line until the returned func is called, for prompts and commands that own the terminal.
func (s *Status) Hold() (release func()) {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	s.holds++
	s.erase()
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.holds--
			s.partial = false
			s.mu.Unlock()
		})
	}
}

// Writer returns w wrapped so that each write clears the line first and redraws it after a finished line.
func (s *Status) Writer(w io.Writer) io.Writer {
	if s == nil {
		return w
	}
	return statusWriter{s: s, w: w}
}

type statusWriter struct {
	s *Status
	w io.Writer
}

func (sw statusWriter) Write(p []byte) (int, error) {
	s := sw.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.erase()
	n, err := sw.w.Write(p)
	if len(p) > 0 {
		s.partial = p[len(p)-1] != '\n'
	}
	s.draw()
	return n, err
}

func (s *Status) loop(stop, done chan struct{}) {
	defer close(done)
	t := time.NewTicker(s.tick)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.mu.Lock()
			s.frame++
			s.draw()
			s.mu.Unlock()
		}
	}
}

// draw writes the line when a task runs and nothing else owns the terminal; callers hold s.mu.
func (s *Status) draw() {
	if s.stop == nil || s.task == "" || s.holds > 0 || s.partial {
		return
	}
	elapsed := FormatDuration(time.Since(s.since))
	if total := time.Since(s.start); total-time.Since(s.since) >= time.Second {
		elapsed += ", total " + FormatDuration(total)
	}
	line := truncate(fmt.Sprintf("%s %s (%s)", spinner[s.frame%len(spinner)], s.task, elapsed), width(s.w)-1)
	if s.color {
		line = cDim + line + cReset
	}
	fmt.Fprint(s.w, "\r"+line+"\033[K")
	s.shown = true
}

func (s *Status) erase() {
	if s.shown {
		fmt.Fprint(s.w, "\r\033[K")
		s.shown = false
	}
}

func width(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if n, _, err := term.GetSize(int(f.Fd())); err == nil && n > 0 {
			return n
		}
	}
	return 80
}

func truncate(s string, n int) string {
	if n <= 1 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// FormatDuration prints tenths of a second under a minute and whole seconds above: 0.4s, 12.3s, 1m12s.
func FormatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return d.Round(time.Second).String()
}
