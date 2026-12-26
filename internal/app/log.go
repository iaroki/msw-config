package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"msw/internal/config"
)

// setupLog logs to the console at output.level and, when enabled, to a per-run file at log.level.
func (s *Session) setupLog() {
	c := s.Config.Config
	opts := &slog.HandlerOptions{Level: levelOf(c.Output.Level)}
	if !c.Output.Timestamps {
		opts.ReplaceAttr = func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey && len(groups) == 0 {
				return slog.Attr{}
			}
			return a
		}
	}
	h := logHandler{handlers: []slog.Handler{slog.NewTextHandler(s.errw, opts)}, redact: s.Hooks.Redact}
	if c.Log.Enabled {
		dir := config.ExpandPath(c.Log.Dir)
		if err := os.MkdirAll(dir, 0o700); err == nil {
			pruneLogs(dir, c.Log.Retention)
			name := fmt.Sprintf("%s-%s.log", time.Now().UTC().Format("20060102T150405Z"), strings.TrimSuffix(filepath.Base(s.SpecPath), ".yaml"))
			if f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				s.logFile = f
				h.handlers = append(h.handlers, slog.NewTextHandler(f, &slog.HandlerOptions{Level: levelOf(c.Log.Level)}))
			}
		}
	}
	s.Log = slog.New(h)
}

func levelOf(name string) slog.Level {
	switch name {
	case "error":
		return slog.LevelError
	case "warn":
		return slog.LevelWarn
	case "debug":
		return slog.LevelDebug
	case "trace":
		return slog.LevelDebug - 4
	}
	return slog.LevelInfo
}

func pruneLogs(dir, retention string) {
	d, err := time.ParseDuration(retention)
	if err != nil || d <= 0 {
		return
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), ".log") && time.Since(info.ModTime()) > d {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// logHandler fans records out to the console and the log file, scrubbing secrets first.
type logHandler struct {
	handlers []slog.Handler
	redact   func(string) string
}

func (h logHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, x := range h.handlers {
		if x.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (h logHandler) Handle(ctx context.Context, r slog.Record) error {
	nr := slog.NewRecord(r.Time, r.Level, h.redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		nr.AddAttrs(h.attr(a))
		return true
	})
	for _, x := range h.handlers {
		if x.Enabled(ctx, r.Level) {
			_ = x.Handle(ctx, nr.Clone())
		}
	}
	return nil
}

func (h logHandler) attr(a slog.Attr) slog.Attr {
	return slog.String(a.Key, h.redact(a.Value.String()))
}

func (h logHandler) WithAttrs(as []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(as))
	for i, a := range as {
		clean[i] = h.attr(a)
	}
	return h.with(func(x slog.Handler) slog.Handler { return x.WithAttrs(clean) })
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return h.with(func(x slog.Handler) slog.Handler { return x.WithGroup(name) })
}

func (h logHandler) with(fn func(slog.Handler) slog.Handler) slog.Handler {
	out := logHandler{handlers: make([]slog.Handler, len(h.handlers)), redact: h.redact}
	for i, x := range h.handlers {
		out.handlers[i] = fn(x)
	}
	return out
}
