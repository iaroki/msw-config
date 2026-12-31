package scripts_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"msw/internal/modules"
	"msw/internal/modules/modtest"
	"msw/internal/modules/scripts"
	"msw/internal/resource"
	"msw/internal/runner"
)

type run struct {
	cmd  runner.Cmd
	body string
}

// harness runs scripts with the real shell inside the fake home, and records each run.
func harness(t *testing.T) (*modtest.Harness, *[]run) {
	h := modtest.New(t, func() []modules.Module {
		m := scripts.New()
		m.Now = func() time.Time { return modtest.Time }
		return []modules.Module{m}
	})
	var runs []run
	exec1 := func(c runner.Cmd) (runner.Output, error) {
		body, _ := os.ReadFile(c.Argv[1])
		runs = append(runs, run{cmd: c, body: string(body)})
		cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
		cmd.Dir = c.Dir
		cmd.Env = append(append(os.Environ(), "HOME="+h.Home), c.Env...)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		if err != nil {
			return runner.Output{Stdout: out.Bytes()}, &runner.ExitError{Cmd: c.String(), Code: cmd.ProcessState.ExitCode(), Stderr: errb.String()}
		}
		return runner.Output{Stdout: out.Bytes()}, nil
	}
	h.Fake.OnFunc("sh", exec1)
	h.Fake.OnFunc("bash", exec1)
	return h, &runs
}

func scriptRuns(runs []run) []run {
	var out []run
	for _, r := range runs {
		if len(r.cmd.Argv) == 2 && r.cmd.Mutates {
			out = append(out, r)
		}
	}
	return out
}

func TestRunOnceAndOnChange(t *testing.T) {
	h, runs := harness(t)
	h.Spec("scripts:\n  hello: \"echo hi >> $HOME/log\"\n")
	p := h.Apply()
	if c := modtest.Change(t, p, "scripts:hello"); c.Action != resource.Create || c.Label != "run" {
		t.Fatalf("first run: %+v", c)
	}
	if got := len(scriptRuns(*runs)); got != 1 {
		t.Fatalf("runs: %d", got)
	}
	r := scriptRuns(*runs)[0]
	if !r.cmd.Stream || !r.cmd.KeepLocale || r.cmd.Dir != h.Repo || r.body != "echo hi >> $HOME/log" {
		t.Fatalf("run command: %+v body %q", r.cmd, r.body)
	}
	st := h.Attrs("scripts:hello")
	if st.String("hash") == "" || st.String("ran") != "2026-01-02T03:04:05Z" || st.String("scope") != "user" {
		t.Fatalf("state: %v", st)
	}
	if s := modtest.Summary(h.Apply()); s != "" {
		t.Fatalf("re-apply must be a no-op:\n%s", s)
	}
	h.Spec("scripts:\n  hello: \"echo hello >> $HOME/log\"\n")
	if c := modtest.Change(t, h.Apply(), "scripts:hello"); c.Action != resource.Update || c.Detail != "script changed" {
		t.Fatalf("body change: %+v", c)
	}
	log, _ := os.ReadFile(h.HomePath("log"))
	if string(log) != "hi\nhello\n" {
		t.Fatalf("log: %q", log)
	}
	h.Spec("scripts:\n  hello:\n    run: \"echo third >> $HOME/log\"\n    onchange: false\n")
	if c := modtest.Change(t, h.Apply(), "scripts:hello"); c.Action != resource.Noop {
		t.Fatalf("onchange false: %+v", c)
	}
	if got := len(scriptRuns(*runs)); got != 2 {
		t.Fatalf("runs: %d", got)
	}
}

func TestCreatesGuard(t *testing.T) {
	h, runs := harness(t)
	modtest.WriteFile(t, h.HomePath(".cargo/bin/rustup"), "x")
	h.Spec("scripts:\n  rustup:\n    run: \"mkdir -p $HOME/.cargo/bin && touch $HOME/.cargo/bin/rustup\"\n    creates: \"~/.cargo/bin/rustup\"\n")
	c := modtest.Change(t, h.Apply(), "scripts:rustup")
	if c.Action != resource.Adopt || c.Detail != "already done (~/.cargo/bin/rustup exists)" {
		t.Fatalf("adopt: %+v", c)
	}
	if len(scriptRuns(*runs)) != 0 {
		t.Fatal("adopt must not run")
	}
	if err := os.Remove(h.HomePath(".cargo/bin/rustup")); err != nil {
		t.Fatal(err)
	}
	c = modtest.Change(t, h.Apply(), "scripts:rustup")
	if c.Action != resource.Update || !c.Drift || c.Detail != "~/.cargo/bin/rustup is missing" {
		t.Fatalf("repair: %+v", c)
	}
	if _, err := os.Stat(h.HomePath(".cargo/bin/rustup")); err != nil {
		t.Fatal("script did not run")
	}
}

func TestUnlessAndWatch(t *testing.T) {
	h, runs := harness(t)
	h.Fake.OnFunc("sh -c", func(c runner.Cmd) (runner.Output, error) {
		if _, err := os.Stat(h.HomePath("done")); err != nil {
			return runner.Output{Code: 1}, &runner.ExitError{Cmd: c.String(), Code: 1}
		}
		return runner.Output{}, nil
	})
	h.Write("tmux.conf", "set -g mouse on\n")
	h.Spec("scripts:\n  plugins:\n    run: \"touch $HOME/done\"\n    unless: \"test -e ~/done\"\n    watch:\n      - \"tmux.conf\"\n")
	if c := modtest.Change(t, h.Apply(), "scripts:plugins"); c.Action != resource.Create {
		t.Fatalf("unless failing: %+v", c)
	}
	if c := modtest.Change(t, h.Apply(), "scripts:plugins"); c.Action != resource.Noop {
		t.Fatalf("unless succeeding: %+v", c)
	}
	h.Write("tmux.conf", "set -g mouse off\n")
	if c := modtest.Change(t, h.Apply(), "scripts:plugins"); c.Action != resource.Update || c.Detail != "script changed" {
		t.Fatalf("watched change re-runs despite the guard: %+v", c)
	}
	if got := len(scriptRuns(*runs)); got != 2 {
		t.Fatalf("runs: %d", got)
	}
}

func TestUndoAndForget(t *testing.T) {
	h, runs := harness(t)
	h.Spec("scripts:\n  a:\n    run: \"touch $HOME/a\"\n    undo: \"rm $HOME/a\"\n  b: \"true\"\n")
	h.Apply()
	h.Spec("")
	p := h.Apply()
	if c := modtest.Change(t, p, "scripts:a"); c.Action != resource.Delete || c.Label != "undo" {
		t.Fatalf("undo: %+v", c)
	}
	if c := modtest.Change(t, p, "scripts:b"); c.Action != resource.Forget {
		t.Fatalf("forget: %+v", c)
	}
	if _, err := os.Stat(h.HomePath("a")); !os.IsNotExist(err) {
		t.Fatal("undo did not run")
	}
	if len(h.State().Addresses()) != 0 {
		t.Fatal("state not cleared")
	}
	last := scriptRuns(*runs)[len(scriptRuns(*runs))-1]
	if last.body != "rm $HOME/a" {
		t.Fatalf("undo body: %q", last.body)
	}
}

func TestFailureKeepsState(t *testing.T) {
	h, _ := harness(t)
	h.Spec("scripts:\n  bad: \"exit 3\"\n")
	if _, err := h.ApplyErr(); err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("failure: %v", err)
	}
	if h.Attrs("scripts:bad") != nil {
		t.Fatal("a failed first run must not be recorded")
	}
	if c := modtest.Change(t, h.Plan(), "scripts:bad"); c.Action != resource.Create {
		t.Fatalf("retried: %+v", c)
	}
}

func TestOptionsAndDryRun(t *testing.T) {
	h, runs := harness(t)
	h.Write("install.sh", "echo from-file > \"$HOME/out\"\n")
	if err := os.MkdirAll(h.HomePath("work"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.Spec("scripts:\n  f:\n    run_file: \"install.sh\"\n    shell: \"bash\"\n    dir: \"~/work\"\n    timeout: 90\n    env:\n      A: \"1\"\n")
	h.Opts.DryRun = true
	h.Fake.DryRun = true
	h.Apply()
	if len(scriptRuns(*runs)) != 0 || h.Attrs("scripts:f") != nil {
		t.Fatal("dry run must not run or record")
	}
	h.Opts.DryRun, h.Fake.DryRun = false, false
	h.Apply()
	r := scriptRuns(*runs)[0]
	if r.cmd.Argv[0] != "bash" || r.cmd.Dir != h.HomePath("work") || r.cmd.Timeout != 90*time.Second || strings.Join(r.cmd.Env, ",") != "A=1" {
		t.Fatalf("options: %+v", r.cmd)
	}
	out, _ := os.ReadFile(h.HomePath("out"))
	if string(out) != "from-file\n" {
		t.Fatalf("run_file output: %q", out)
	}
}

func TestSensitiveEnv(t *testing.T) {
	h, runs := harness(t)
	h.Spec("secrets:\n  tok: \"hunter2\"\nscripts:\n  s:\n    run: \"test \\\"$TOK\\\" = hunter2\"\n    env:\n      TOK: \"${secret.tok}\"\n")
	p := h.Apply()
	if c := modtest.Change(t, p, "scripts:s"); !c.Sensitive {
		t.Fatal("change must be sensitive")
	}
	r := scriptRuns(*runs)[0]
	for _, a := range r.cmd.Argv {
		if strings.Contains(a, "hunter2") {
			t.Fatal("secret on argv")
		}
	}
	raw, _ := os.ReadFile(h.Store.Path)
	if bytes.Contains(raw, []byte("hunter2")) {
		t.Fatal("secret in state")
	}
	found := false
	for _, s := range h.Secrets.Added {
		found = found || s == "hunter2"
	}
	if !found {
		t.Fatal("secret not registered for redaction")
	}
	h.Spec("secrets:\n  tok: \"hunter3\"\nscripts:\n  s:\n    run: \"test \\\"$TOK\\\" = hunter2\"\n    env:\n      TOK: \"${secret.tok}\"\n")
	if c := modtest.Change(t, h.Plan(), "scripts:s"); c.Action != resource.Update {
		t.Fatalf("a changed secret re-runs: %+v", c)
	}
}

func TestOrderingRunsLast(t *testing.T) {
	h, _ := harness(t)
	h.Spec("scripts:\n  a: \"true\"\n  b:\n    run: \"true\"\n    requires:\n      - \"scripts:a\"\n")
	p := h.Plan()
	if len(p.Waves) != 2 || p.Waves[0][0].ID != "a" || p.Waves[1][0].ID != "b" {
		t.Fatalf("waves: %v", p.Waves)
	}
	if filepath.Base(h.Repo) != "repo" {
		t.Fatal("harness")
	}
}

func TestMissingExplicitDirFails(t *testing.T) {
	h, runs := harness(t)
	h.Spec("scripts:\n  s:\n    run: \"touch marker\"\n    dir: \"~/missing\"\n")
	if _, err := h.ApplyErr(); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("a missing dir must fail the script: %v", err)
	}
	if len(scriptRuns(*runs)) != 0 || h.Attrs("scripts:s") != nil {
		t.Fatal("the script must not run anywhere else")
	}
}
