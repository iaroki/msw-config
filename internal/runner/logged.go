package runner

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// Logged logs the commands a Runner runs and redacts secrets from what it logs and from the errors it returns.
type Logged struct {
	Runner Runner
	// Method is the privilege tool shown for privileged commands.
	Method string
	Log    *slog.Logger
	Redact func(string) string
}

func (l *Logged) Run(ctx context.Context, c Cmd) (Output, error) {
	out, err := l.Runner.Run(ctx, c)
	args := make([]string, len(c.Argv))
	for i, a := range c.Argv {
		args[i] = l.redact(a)
	}
	// Arguments are redacted before quoting, which would split a secret holding a quote or a space.
	raw, shown := c.display(tool(l.Method)), Cmd{Argv: args, Sudo: c.Sudo}.display(tool(l.Method))
	if out.Skipped {
		l.log(slog.LevelInfo, "dry run: skipped", "cmd", shown)
		return out, err
	}
	l.log(slog.LevelDebug, "ran", "cmd", shown, "code", out.Code, "duration", out.Duration.Round(time.Millisecond).String())
	if err == nil {
		return out, nil
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		red := &ExitError{Cmd: shown, Code: ee.Code, Stderr: l.redact(ee.Stderr)}
		l.log(slog.LevelDebug, "failed", "cmd", shown, "stderr", strings.TrimSpace(red.Stderr))
		return out, red
	}
	msg := l.redact(strings.Replace(err.Error(), raw, shown, 1))
	l.log(slog.LevelDebug, "failed", "cmd", shown, "error", msg)
	return out, &redactedError{msg: msg, err: err}
}

func (l *Logged) redact(s string) string {
	if l.Redact == nil {
		return s
	}
	return l.Redact(s)
}

func (l *Logged) log(level slog.Level, msg string, args ...any) {
	if l.Log != nil {
		l.Log.Log(context.Background(), level, msg, args...)
	}
}

// redactedError shows a redacted message and keeps the original for errors.Is and errors.As.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }
