package ui

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.b.String()
	l.b.Reset()
	return s
}

func TestStatus(t *testing.T) {
	var buf lockedBuffer
	st := NewStatus(&buf, false)
	st.tick = time.Hour
	st.Task("early")
	if got := buf.take(); got != "" {
		t.Fatalf("drawn before Begin: %q", got)
	}
	st.Begin()
	st.Task("observing packages.system")
	if got := buf.take(); !strings.HasPrefix(got, "\r⠋ observing packages.system (0.0s)") || !strings.HasSuffix(got, "\033[K") {
		t.Fatalf("task line: %q", got)
	}
	w := st.Writer(&buf)
	_, _ = w.Write([]byte("  + git install (1s)\n"))
	if got := buf.take(); !strings.HasPrefix(got, "\r\033[K  + git install (1s)\n\r⠋ observing") {
		t.Fatalf("line above the status: %q", got)
	}
	_, _ = w.Write([]byte("Password: "))
	if got := buf.take(); got != "\r\033[KPassword: " {
		t.Fatalf("partial line: %q", got)
	}
	_, _ = w.Write([]byte("\n"))
	if got := buf.take(); !strings.HasPrefix(got, "\n\r⠋ observing") {
		t.Fatalf("redraw after the line ends: %q", got)
	}
	release := st.Hold()
	if got := buf.take(); got != "\r\033[K" {
		t.Fatalf("hold: %q", got)
	}
	st.Task("planning files")
	if got := buf.take(); got != "" {
		t.Fatalf("drawn while held: %q", got)
	}
	release()
	release()
	st.Task("checking files")
	if got := buf.take(); !strings.Contains(got, "checking files") {
		t.Fatalf("after release: %q", got)
	}
	st.End()
	if got := buf.take(); got != "\r\033[K" {
		t.Fatalf("end: %q", got)
	}
	st.Task("late")
	if got := buf.take(); got != "" {
		t.Fatalf("drawn after End: %q", got)
	}

	var none *Status
	none.Begin()
	none.Task("x")
	none.Hold()()
	none.End()
	if none.Writer(&buf) != &buf {
		t.Fatal("nil status wraps the writer")
	}
}

func TestStatusTicks(t *testing.T) {
	var buf lockedBuffer
	st := NewStatus(&buf, true)
	st.tick = time.Millisecond
	st.Begin()
	st.Task("on_change: systemctl restart keyd")
	time.Sleep(20 * time.Millisecond)
	st.End()
	got := buf.take()
	if !strings.Contains(got, "⠙") || !strings.Contains(got, cDim) {
		t.Fatalf("no spinner frames: %q", got)
	}
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		400 * time.Millisecond:                    "0.4s",
		12340 * time.Millisecond:                  "12.3s",
		72*time.Second + 400*time.Millisecond:     "1m12s",
		time.Hour + 2*time.Minute + 3*time.Second: "1h2m3s",
	} {
		if got := FormatDuration(d); got != want {
			t.Errorf("FormatDuration(%s) = %q, want %q", d, got, want)
		}
	}
	if got := truncate("⠋ packages.system: install a, b, c", 12); got != "⠋ packages.…" {
		t.Errorf("truncate: %q", got)
	}
}
