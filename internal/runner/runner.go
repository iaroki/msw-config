// Package runner executes external commands: locally, through sudo or doas, as a dry run, or faked in tests.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type Cmd struct {
	Argv []string
	// Env entries are KEY=VALUE pairs added to the environment. Privileged commands get them through env(1)
	// on their argv, where any local user can read them, so they must never carry secrets.
	Env  []string
	Sudo bool
	// Stdin is fed to the process; it is never logged.
	Stdin []byte
	Dir   string
	// Mutates marks commands that change the system; dry runs skip them.
	Mutates bool
	// Stream sends output to the terminal (interactive installers).
	Stream  bool
	Timeout time.Duration
	// KeepLocale leaves the user's locale alone instead of forcing LC_ALL=C (user scripts).
	KeepLocale bool
}

// String shows the command as typed, with a sudo prefix when it runs privileged.
func (c Cmd) String() string { return c.display("sudo") }

func (c Cmd) display(tool string) string {
	s := strings.Join(quoteArgs(c.Argv), " ")
	if c.Sudo {
		s = tool + " " + s
	}
	return s
}

func quoteArgs(argv []string) []string {
	out := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\"'$&|;<>*?()") {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
			continue
		}
		out[i] = a
	}
	return out
}

type Output struct {
	Stdout   []byte
	Stderr   []byte
	Code     int
	Duration time.Duration
	// Skipped is set when a dry run did not execute the command.
	Skipped bool
}

// ExitError is a command that ran and exited non-zero.
type ExitError struct {
	Cmd    string
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if lines := strings.Split(msg, "\n"); len(lines) > 8 {
		msg = strings.Join(lines[len(lines)-8:], "\n")
	}
	if msg == "" {
		return fmt.Sprintf("%s: exit status %d", e.Cmd, e.Code)
	}
	return fmt.Sprintf("%s: exit status %d: %s", e.Cmd, e.Code, msg)
}

// ErrSudoPassword means the privilege tool needs a password in a non-interactive run.
var ErrSudoPassword = errors.New("the privilege tool needs a password; run interactively or allow it without one (sudo NOPASSWD, doas nopass)")

type Runner interface {
	Run(ctx context.Context, c Cmd) (Output, error)
}

// Local runs commands on this machine.
type Local struct {
	// Method is "sudo" or "doas".
	Method string
	IsRoot bool
	DryRun bool
	// Privilege, when set, authenticates before the first privileged command runs.
	Privilege *Privilege
	Stdout    io.Writer
	Stderr    io.Writer
}

func tool(method string) string {
	if method == "" {
		return "sudo"
	}
	return method
}

// localeEnv makes tools print untranslated output, which msw parses.
const localeEnv = "LC_ALL=C"

// waitDelay bounds the wait for output pipes that a command's background children keep open after it exits or is killed.
var waitDelay = 5 * time.Second // 5s

func (l *Local) privileged(c Cmd) bool { return c.Sudo && !l.IsRoot }

// argv passes the environment through env(1), since sudo and doas reset it.
func (l *Local) argv(c Cmd) []string {
	if !l.privileged(c) {
		return c.Argv
	}
	argv := []string{tool(l.Method), "-n", "env"}
	if !c.KeepLocale {
		argv = append(argv, localeEnv)
	}
	argv = append(argv, c.Env...)
	return append(argv, c.Argv...)
}

func (l *Local) Run(ctx context.Context, c Cmd) (Output, error) {
	if len(c.Argv) == 0 {
		return Output{}, errors.New("empty command")
	}
	shown := c.display(tool(l.Method))
	if l.DryRun && c.Mutates {
		return Output{Skipped: true}, nil
	}
	if l.privileged(c) && l.Privilege != nil {
		if err := l.Privilege.Acquire(ctx); err != nil {
			return Output{}, fmt.Errorf("%s: %w", shown, err)
		}
	}
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	argv := l.argv(c)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = c.Dir
	cmd.WaitDelay = waitDelay
	cmd.Env = os.Environ()
	if !l.privileged(c) {
		cmd.Env = append(cmd.Env, c.Env...)
		if !c.KeepLocale {
			cmd.Env = append(cmd.Env, localeEnv)
		}
	}
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if c.Stream {
		if l.Stdout != nil {
			cmd.Stdout = io.MultiWriter(&stdout, l.Stdout)
		}
		if l.Stderr != nil {
			cmd.Stderr = io.MultiWriter(&stderr, l.Stderr)
		}
	}
	start := time.Now()
	err := cmd.Run()
	out := Output{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Duration: time.Since(start)}
	if cmd.ProcessState != nil {
		out.Code = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		if ctx.Err() != nil {
			return out, fmt.Errorf("%s: %w", shown, ctx.Err())
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out, &ExitError{Cmd: shown, Code: out.Code, Stderr: stderr.String()}
		}
		if !errors.Is(err, exec.ErrWaitDelay) {
			return out, fmt.Errorf("%s: %w", shown, err)
		}
	}
	return out, nil
}

// Privilege authenticates sudo or doas once per run, the first time it is needed, and keeps the sudo timestamp fresh.
type Privilege struct {
	Method    string
	Keepalive time.Duration
	// Interactive lets Acquire ask for the password on the terminal; otherwise it only checks that none is needed.
	Interactive bool
	// Hold, when set, hides the progress line while the password prompt owns the terminal.
	Hold func() (release func())

	mu   sync.Mutex
	done bool
	err  error
	stop chan struct{}
}

// Acquire authenticates on the first call ("sudo -v" or "doas true" on the terminal, "-n true" otherwise);
// later calls return the first outcome.
func (p *Privilege) Acquire(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.done {
		p.err = p.acquire(ctx)
		p.done = true
	}
	return p.err
}

func (p *Privilege) acquire(ctx context.Context) error {
	if os.Geteuid() == 0 {
		return nil
	}
	t := tool(p.Method)
	if !p.Interactive {
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, t, "-n", "true")
		cmd.Stderr = &stderr
		err := cmd.Run()
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			return fmt.Errorf("%w (%s -n true: %s)", ErrSudoPassword, t, strings.TrimSpace(stderr.String()))
		case err != nil:
			return fmt.Errorf("privilege tool %s: %w", t, err)
		}
		return nil
	}
	args := []string{"true"}
	if t == "sudo" {
		args = []string{"-v"}
	}
	cmd := exec.CommandContext(ctx, t, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if p.Hold != nil {
		defer p.Hold()()
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", t, args[0], err)
	}
	if p.Keepalive > 0 && t == "sudo" {
		p.stop = make(chan struct{})
		go keepalive(p.Keepalive, p.stop)
	}
	return nil
}

func keepalive(every time.Duration, stop <-chan struct{}) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			_ = exec.Command("sudo", "-n", "-v").Run()
		case <-stop:
			return
		}
	}
}

// Release stops the keepalive; it is safe to call more than once.
func (p *Privilege) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
}
