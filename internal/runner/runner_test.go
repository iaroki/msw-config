package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCmdString(t *testing.T) {
	c := Cmd{Argv: []string{"apt-get", "install", "a b", "x'y", "", "plain"}, Sudo: true}
	if got := c.String(); got != `sudo apt-get install 'a b' 'x'\''y' '' plain` {
		t.Fatalf("got %s", got)
	}
}

func TestPrivilegedArgv(t *testing.T) {
	c := Cmd{Argv: []string{"apt-get", "update"}, Sudo: true, Env: []string{"DEBIAN_FRONTEND=noninteractive"}}
	for _, tc := range []struct {
		l    *Local
		want string
	}{
		{&Local{}, "sudo -n env LC_ALL=C DEBIAN_FRONTEND=noninteractive apt-get update"},
		{&Local{Method: "doas"}, "doas -n env LC_ALL=C DEBIAN_FRONTEND=noninteractive apt-get update"},
		{&Local{IsRoot: true}, "apt-get update"},
	} {
		if got := strings.Join(tc.l.argv(c), " "); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
	if got := strings.Join((&Local{}).argv(Cmd{Argv: []string{"id"}}), " "); got != "id" {
		t.Errorf("unprivileged: %q", got)
	}
}

func TestPrivilegedEnv(t *testing.T) {
	passthrough := writeScript(t, "#!/bin/sh\nshift\nexec \"$@\"\n")
	out, err := (&Local{Method: passthrough}).Run(context.Background(), Cmd{Argv: []string{"sh", "-c", `printf '%s %s' "$MSW_T" "$LC_ALL"`}, Env: []string{"MSW_T=v"}, Sudo: true})
	if err != nil || string(out.Stdout) != "v C" {
		t.Fatalf("env under the privilege tool: %q %v", out.Stdout, err)
	}
}

func TestShownWithPrivilegeTool(t *testing.T) {
	var logs bytes.Buffer
	l := &Logged{Runner: &Local{Method: "doas", DryRun: true}, Method: "doas", Log: slog.New(slog.NewTextHandler(&logs, nil))}
	if _, err := l.Run(context.Background(), Cmd{Argv: []string{"apt-get", "update"}, Sudo: true, Mutates: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `cmd="doas apt-get update"`) {
		t.Fatalf("log:\n%s", logs.String())
	}
}

func TestLocalRun(t *testing.T) {
	ctx := context.Background()
	l := &Local{}
	out, err := l.Run(ctx, Cmd{Argv: []string{"sh", "-c", `printf '%s %s' "$MSW_T" "$LC_ALL"; cat`}, Env: []string{"MSW_T=v"}, Stdin: []byte("|in")})
	if err != nil || string(out.Stdout) != "v C|in" {
		t.Fatalf("run: %q %v", out.Stdout, err)
	}
	_, err = l.Run(ctx, Cmd{Argv: []string{"sh", "-c", "echo bad >&2; exit 3"}})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 3 || err.Error() != "sh -c 'echo bad >&2; exit 3': exit status 3: bad" {
		t.Fatalf("exit error: %v", err)
	}
	if _, err := l.Run(ctx, Cmd{}); err == nil {
		t.Fatal("empty command ran")
	}
	start := time.Now()
	_, err = l.Run(ctx, Cmd{Argv: []string{"sleep", "5"}, Timeout: 50 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second { // 3s
		t.Fatalf("timeout: %v after %s", err, time.Since(start))
	}
}

// A background child that keeps the output pipes open must not hold up the command, nor its timeout.
func TestBackgroundChildDoesNotBlock(t *testing.T) {
	old := waitDelay
	waitDelay = 100 * time.Millisecond
	t.Cleanup(func() { waitDelay = old })
	ctx := context.Background()
	start := time.Now()
	out, err := (&Local{}).Run(ctx, Cmd{Argv: []string{"sh", "-c", "sleep 5 & echo started"}})
	if err != nil || string(out.Stdout) != "started\n" || time.Since(start) > 3*time.Second { // 3s
		t.Fatalf("background child: %q %v after %s", out.Stdout, err, time.Since(start))
	}
	start = time.Now()
	_, err = (&Local{}).Run(ctx, Cmd{Argv: []string{"sh", "-c", "sleep 5; :"}, Timeout: 50 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second { // 3s
		t.Fatalf("timeout with a grandchild: %v after %s", err, time.Since(start))
	}
}

func TestDryRunSkipsMutations(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "touched")
	l := &Local{DryRun: true}
	out, err := l.Run(context.Background(), Cmd{Argv: []string{"touch", marker}, Mutates: true, Sudo: true})
	if err != nil || !out.Skipped {
		t.Fatalf("dry run: %+v %v", out, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("mutating command ran in a dry run")
	}
	out, err = l.Run(context.Background(), Cmd{Argv: []string{"echo", "read"}})
	if err != nil || out.Skipped || string(out.Stdout) != "read\n" {
		t.Fatalf("read-only command in a dry run: %+v %v", out, err)
	}
}

func TestRedaction(t *testing.T) {
	var logs bytes.Buffer
	l := &Logged{
		Runner: &Local{},
		Log:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Redact: func(s string) string { return strings.ReplaceAll(s, "s3cret", "[redacted]") },
	}
	_, err := l.Run(context.Background(), Cmd{Argv: []string{"sh", "-c", "echo token s3cret >&2; exit 1", "s3cret"}})
	if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "token [redacted]") {
		t.Fatalf("error: %v", err)
	}
	if strings.Contains(logs.String(), "s3cret") || !strings.Contains(logs.String(), "[redacted]") {
		t.Fatalf("log:\n%s", logs.String())
	}
	logs.Reset()
	l.Runner = &Local{DryRun: true}
	_, _ = l.Run(context.Background(), Cmd{Argv: []string{"echo", "s3cret"}, Mutates: true})
	if strings.Contains(logs.String(), "s3cret") || !strings.Contains(logs.String(), "dry run: skipped") {
		t.Fatalf("dry-run log:\n%s", logs.String())
	}
	logs.Reset()
	l.Redact = func(s string) string { return strings.ReplaceAll(s, "it's s3cret", "[redacted]") }
	_, _ = l.Run(context.Background(), Cmd{Argv: []string{"echo", "it's s3cret"}, Mutates: true})
	if strings.Contains(logs.String(), "s3cret") {
		t.Fatalf("a quoted argument escaped redaction:\n%s", logs.String())
	}
	l.Runner = &Local{}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.Run(canceled, Cmd{Argv: []string{"echo", "it's s3cret"}}); err == nil || strings.Contains(err.Error(), "s3cret") || !errors.Is(err, context.Canceled) {
		t.Fatalf("a quoted argument escaped redaction in the error: %v", err)
	}
	l.Redact = func(s string) string { return strings.ReplaceAll(s, "s3cret", "[redacted]") }
	l.Runner = &Local{Method: "/nonexistent/s3cret-tool"}
	_, err = l.Run(context.Background(), Cmd{Argv: []string{"true"}, Sudo: true})
	if err == nil || strings.Contains(err.Error(), "s3cret") || !errors.Is(err, exec.ErrNotFound) && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("other error: %v", err)
	}
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// stubTool writes a fake privilege tool that appends its arguments to a log, prints stderr and exits with code.
func stubTool(t *testing.T, stderr string, code int) (tool, calls string) {
	t.Helper()
	calls = filepath.Join(t.TempDir(), "calls")
	return writeScript(t, "#!/bin/sh\necho \"$*\" >> '"+calls+"'\necho '"+stderr+"' >&2\nexit "+strconv.Itoa(code)+"\n"), calls
}

func TestPrivilegeGate(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root needs no privilege tool")
	}
	ctx := context.Background()
	for _, msg := range []string{"sudo: a password is required", "doas: Authentication required"} {
		bin, calls := stubTool(t, msg, 1)
		l := &Local{Method: bin, Privilege: &Privilege{Method: bin}}
		if _, err := l.Run(ctx, Cmd{Argv: []string{"true"}}); err != nil {
			t.Fatalf("unprivileged command: %v", err)
		}
		if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("an unprivileged command asked for privilege")
		}
		for range 2 {
			if _, err := l.Run(ctx, Cmd{Argv: []string{"apt-get", "update"}, Sudo: true}); !errors.Is(err, ErrSudoPassword) || !strings.Contains(err.Error(), msg) {
				t.Fatalf("%s: %v", msg, err)
			}
		}
		if got, _ := os.ReadFile(calls); string(got) != "-n true\n" {
			t.Fatalf("%s: tool calls %q, want one check and no command", msg, got)
		}
	}
}

func TestPrivilegeNonInteractive(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root needs no privilege tool")
	}
	ctx := context.Background()
	ok, calls := stubTool(t, "", 0)
	p := &Privilege{Method: ok}
	if err := p.Acquire(ctx); err != nil {
		t.Fatalf("passwordless: %v", err)
	}
	if err := p.Acquire(ctx); err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	if got, _ := os.ReadFile(calls); string(got) != "-n true\n" {
		t.Fatalf("tool calls %q, want one check", got)
	}
	err := (&Privilege{Method: filepath.Join(t.TempDir(), "nope")}).Acquire(ctx)
	if err == nil || errors.Is(err, ErrSudoPassword) {
		t.Fatalf("missing tool: %v", err)
	}
	p.Release()
	p.Release()
}

func TestFake(t *testing.T) {
	f := (&Fake{}).On("dpkg-query", "a\n").On("dpkg-query -W vim", "vim\n").Fail("apt-get remove", 100, "E: nope")
	ctx := context.Background()
	if out, _ := f.Run(ctx, Cmd{Argv: []string{"dpkg-query", "-W", "vim"}}); string(out.Stdout) != "vim\n" {
		t.Fatalf("later rule should win: %q", out.Stdout)
	}
	if out, _ := f.Run(ctx, Cmd{Argv: []string{"dpkg-query", "-l"}}); string(out.Stdout) != "a\n" {
		t.Fatalf("prefix rule: %q", out.Stdout)
	}
	var ee *ExitError
	if _, err := f.Run(ctx, Cmd{Argv: []string{"apt-get", "remove", "x"}, Sudo: true, Mutates: true}); !errors.As(err, &ee) || ee.Code != 100 {
		t.Fatalf("fail rule: %v", err)
	}
	if _, err := f.Run(ctx, Cmd{Argv: []string{"other"}}); err != nil {
		t.Fatalf("lenient: %v", err)
	}
	if !slices.Equal(f.Mutations(), []string{"sudo apt-get remove x"}) || len(f.Commands()) != 4 {
		t.Fatalf("recorded: %v", f.Commands())
	}
	f.Reset()
	f.DryRun = true
	out, err := f.Run(ctx, Cmd{Argv: []string{"apt-get", "remove", "x"}, Mutates: true})
	if err != nil || !out.Skipped || len(f.Mutations()) != 1 {
		t.Fatalf("dry run: %+v %v %v", out, err, f.Mutations())
	}
	if out, _ := f.Run(ctx, Cmd{Argv: []string{"dpkg-query", "-l"}}); out.Skipped || string(out.Stdout) != "a\n" {
		t.Fatalf("dry run read: %+v", out)
	}
	f.Reset()
	f.DryRun = false
	f.Strict = true
	if _, err := f.Run(ctx, Cmd{Argv: []string{"other"}}); err == nil || len(f.Commands()) != 1 {
		t.Fatalf("strict: %v", err)
	}
}

func TestRedactWriter(t *testing.T) {
	var b strings.Builder
	w := &RedactWriter{W: &b, Redact: func(s string) string { return strings.ReplaceAll(s, "hunter2", "(sensitive)") }}
	if n, err := w.Write([]byte("token=hunter2\n")); err != nil || n != 14 {
		t.Fatal(n, err)
	}
	if got := b.String(); got != "token=(sensitive)\n" {
		t.Fatalf("got %q", got)
	}
}

func TestKeepLocale(t *testing.T) {
	l := &Local{Method: "sudo"}
	if got := strings.Join(l.argv(Cmd{Argv: []string{"x"}, Sudo: true, KeepLocale: true}), " "); got != "sudo -n env x" {
		t.Fatalf("argv: %s", got)
	}
	if got := strings.Join(l.argv(Cmd{Argv: []string{"x"}, Sudo: true}), " "); got != "sudo -n env LC_ALL=C x" {
		t.Fatalf("argv: %s", got)
	}
}
