package git_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/modules"
	"msw/internal/modules/git"
	"msw/internal/modules/modtest"
	"msw/internal/resource"
	"msw/internal/runner"
)

func gitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

type origin struct {
	t    *testing.T
	bare string
	work string
}

// newOrigin makes a bare repo with tags v1 and v2 on main, reachable over file://.
func newOrigin(t *testing.T) *origin {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	cfg := filepath.Join(root, "gitconfig")
	if err := os.WriteFile(cfg, []byte("[user]\n\tname = t\n\temail = t@example.com\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n[protocol \"file\"]\n\tallow = always\n[init]\n\tdefaultBranch = main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	o := &origin{t: t, bare: filepath.Join(root, "origin.git"), work: filepath.Join(root, "work")}
	gitCmd(t, root, "init", "--bare", "-b", "main", o.bare)
	gitCmd(t, root, "clone", o.bare, o.work)
	o.commit("a.txt", "1")
	gitCmd(t, o.work, "tag", "v1")
	o.commit("a.txt", "2")
	gitCmd(t, o.work, "tag", "v2")
	gitCmd(t, o.work, "push", "origin", "main", "--tags")
	return o
}

func (o *origin) commit(name, body string) string {
	o.t.Helper()
	modtest.WriteFile(o.t, filepath.Join(o.work, name), body)
	gitCmd(o.t, o.work, "add", name)
	gitCmd(o.t, o.work, "commit", "-m", body)
	return gitCmd(o.t, o.work, "rev-parse", "HEAD")
}

func (o *origin) url() string { return "file://" + o.bare }

func (o *origin) rev(ref string) string { return gitCmd(o.t, o.work, "rev-parse", ref+"^{commit}") }

func harness(t *testing.T) *modtest.Harness {
	h := modtest.New(t, func() []modules.Module { return []modules.Module{git.New()} })
	h.Run = &runner.Local{}
	return h
}

func head(t *testing.T, dir string) string { return gitCmd(t, dir, "rev-parse", "HEAD") }

func TestCloneDefaultBranch(t *testing.T) {
	o := newOrigin(t)
	h := harness(t)
	h.Spec("git:\n  ~/src/r: \"" + o.url() + "\"\n")
	p := h.Apply()
	if c := modtest.Change(t, p, "git:~/src/r"); c.Action != resource.Create || c.Label != "clone" {
		t.Fatalf("clone: %+v", c)
	}
	dir := h.HomePath("src/r")
	if head(t, dir) != o.rev("v2") {
		t.Fatal("default branch not cloned")
	}
	st := h.Attrs("git:~/src/r")
	if !st.Bool("created") || st.String("kind") != git.KindDefault || st.String("commit") != o.rev("v2") {
		t.Fatalf("state: %v", st)
	}
	if s := modtest.Summary(h.Apply()); s != "" {
		t.Fatalf("re-apply:\n%s", s)
	}
}

func TestTagAndCommitPins(t *testing.T) {
	o := newOrigin(t)
	h := harness(t)
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"v1\"\n    depth: 1\n")
	h.Apply()
	dir := h.HomePath("r")
	if head(t, dir) != o.rev("v1") {
		t.Fatal("tag v1 not checked out")
	}
	if st := h.Attrs("git:~/r"); st.String("kind") != git.KindTag {
		t.Fatalf("kind: %v", st)
	}
	if s := modtest.Summary(h.Apply()); s != "" {
		t.Fatalf("pinned re-apply:\n%s", s)
	}
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"v2\"\n    depth: 1\n")
	c := modtest.Change(t, h.Apply(), "git:~/r")
	if c.Action != resource.Update || c.Label != "checkout v2" {
		t.Fatalf("tag change: %+v", c)
	}
	if head(t, dir) != o.rev("v2") {
		t.Fatal("v2 not checked out")
	}
	v1 := o.rev("v1")
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"" + v1 + "\"\n")
	h.Apply()
	if head(t, dir) != v1 {
		t.Fatal("commit pin not checked out")
	}
	gitCmd(t, dir, "checkout", "-q", o.rev("v2"))
	c = modtest.Change(t, h.Plan(), "git:~/r")
	if c.Action != resource.Update || !c.Drift {
		t.Fatalf("moved HEAD is drift: %+v", c)
	}
}

func TestDirtyAndOriginMismatchBlock(t *testing.T) {
	o := newOrigin(t)
	other := newOrigin(t)
	h := harness(t)
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"v1\"\n")
	h.Apply()
	modtest.WriteFile(t, filepath.Join(h.HomePath("r"), "a.txt"), "local edit")
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"v2\"\n")
	if c := modtest.Change(t, h.Plan(), "git:~/r"); !strings.Contains(c.Blocked, "local changes") {
		t.Fatalf("dirty: %+v", c)
	}
	h.Spec("git:\n  ~/r: \"" + other.url() + "\"\n")
	if c := modtest.Change(t, h.Plan(), "git:~/r"); !strings.Contains(c.Blocked, "is a clone of") {
		t.Fatalf("origin mismatch: %+v", c)
	}
	modtest.WriteFile(t, h.HomePath("plain/file"), "x")
	h.Spec("git:\n  ~/plain: \"" + o.url() + "\"\n")
	if c := modtest.Change(t, h.Plan(), "git:~/plain"); !strings.Contains(c.Blocked, "not a git repository") {
		t.Fatalf("not a repo: %+v", c)
	}
}

func TestAdoptAndRemoval(t *testing.T) {
	o := newOrigin(t)
	h := harness(t)
	gitCmd(t, h.Home, "clone", "-q", o.url(), h.HomePath("mine"))
	h.Spec("git:\n  ~/mine: \"" + strings.TrimSuffix(o.url(), ".git") + "\"\n  ~/made: \"" + o.url() + "\"\n  ~/dirty: \"" + o.url() + "\"\n  ~/ahead: \"" + o.url() + "\"\n  ~/ignored: \"" + o.url() + "\"\n")
	p := h.Apply()
	if c := modtest.Change(t, p, "git:~/mine"); c.Action != resource.Adopt {
		t.Fatalf("adopt: %+v", c)
	}
	modtest.WriteFile(t, filepath.Join(h.HomePath("dirty"), "new.txt"), "untracked")
	modtest.WriteFile(t, filepath.Join(h.HomePath("ahead"), "b.txt"), "x")
	gitCmd(t, h.HomePath("ahead"), "add", "b.txt")
	gitCmd(t, h.HomePath("ahead"), "commit", "-qm", "local")
	modtest.WriteFile(t, filepath.Join(h.HomePath("ignored"), ".git", "info", "exclude"), ".env\n")
	modtest.WriteFile(t, filepath.Join(h.HomePath("ignored"), ".env"), "TOKEN=x")
	h.Spec("")
	p = h.Apply()
	for addr, want := range map[string]resource.Action{"git:~/mine": resource.Forget, "git:~/made": resource.Delete, "git:~/dirty": resource.Forget, "git:~/ahead": resource.Forget, "git:~/ignored": resource.Forget} {
		if c := modtest.Change(t, p, addr); c.Action != want {
			t.Errorf("%s: %s (%s), want %s", addr, c.Action, c.Detail, want)
		}
	}
	if _, err := os.Stat(h.HomePath("made")); !os.IsNotExist(err) {
		t.Error("created clean clone not deleted")
	}
	for _, d := range []string{"mine", "dirty", "ahead", "ignored"} {
		if _, err := os.Stat(h.HomePath(d)); err != nil {
			t.Errorf("%s must stay: %v", d, err)
		}
	}
}

func TestUpgradeFastForwards(t *testing.T) {
	o := newOrigin(t)
	h := harness(t)
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"main\"\n")
	h.Apply()
	newHead := o.commit("a.txt", "3")
	gitCmd(t, o.work, "push", "-q", "origin", "main")
	if s := modtest.Summary(h.Plan()); s != "" {
		t.Fatalf("a branch does not move on apply:\n%s", s)
	}
	e, err := h.Engine()
	if err != nil {
		t.Fatal(err)
	}
	if err := (git.New()).Upgrade(context.Background(), e.RT, nil); err != nil {
		t.Fatal(err)
	}
	if head(t, h.HomePath("r")) != newHead {
		t.Fatal("not fast-forwarded")
	}
	if got, _ := e.RT.State.Get(resource.Addr("git", "~/r")); got.String("commit") != newHead {
		t.Fatalf("upgrade must record the new commit: %v", got)
	}
}

func TestSwitchBranchAndSubmodules(t *testing.T) {
	o := newOrigin(t)
	sub := newOrigin(t)
	gitCmd(t, o.work, "checkout", "-qb", "dev")
	gitCmd(t, o.work, "submodule", "add", "-q", sub.url(), "sub")
	gitCmd(t, o.work, "commit", "-qm", "sub")
	gitCmd(t, o.work, "push", "-q", "origin", "dev")
	h := harness(t)
	h.Spec("git:\n  ~/r: \"" + o.url() + "\"\n")
	h.Apply()
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"dev\"\n    submodules: true\n")
	c := modtest.Change(t, h.Apply(), "git:~/r")
	if c.Label != "switch to dev" {
		t.Fatalf("switch: %+v", c)
	}
	if b := gitCmd(t, h.HomePath("r"), "symbolic-ref", "--short", "HEAD"); b != "dev" {
		t.Fatalf("branch: %s", b)
	}
	if _, err := os.Stat(filepath.Join(h.HomePath("r"), "sub", "a.txt")); err != nil {
		t.Fatalf("submodule not checked out: %v", err)
	}
}

func TestNormalizeURL(t *testing.T) {
	same := [][2]string{
		{"https://github.com/tmux-plugins/tpm", "git@github.com:tmux-plugins/tpm.git"},
		{"https://GitHub.com/a/b/", "ssh://git@github.com:22/a/b.git"},
		{"file:///tmp/x.git", "/tmp/x"},
	}
	for _, p := range same {
		if git.NormalizeURL(p[0]) != git.NormalizeURL(p[1]) {
			t.Errorf("%s vs %s: %s != %s", p[0], p[1], git.NormalizeURL(p[0]), git.NormalizeURL(p[1]))
		}
	}
	if git.NormalizeURL("https://github.com/a/b") == git.NormalizeURL("https://github.com/a/c") {
		t.Error("different repos compare equal")
	}
}

func TestArgvFake(t *testing.T) {
	h := modtest.New(t, func() []modules.Module { return []modules.Module{git.New()} })
	h.Fake.On("git ls-remote", "abc\trefs/tags/v1\n0123456789abcdef0123456789abcdef01234567\trefs/tags/v1^{}\n")
	h.Spec("git:\n  ~/r:\n    repo: \"https://example.com/r\"\n    ref: \"v1\"\n    depth: 1\n    submodules: true\n")
	h.Apply()
	var clone string
	for _, c := range h.Fake.Calls {
		if c.Mutates {
			clone = c.String()
		}
		if strings.Join(c.Env, " ") != "GIT_TERMINAL_PROMPT=0" {
			t.Errorf("env: %v", c.Env)
		}
	}
	want := "git clone --depth 1 --branch v1 --recurse-submodules -- https://example.com/r " + h.HomePath("r")
	if clone != want {
		t.Fatalf("clone argv:\n got %s\nwant %s", clone, want)
	}
}

func TestRollbackPinsBranchToRecordedCommit(t *testing.T) {
	o := newOrigin(t)
	h := harness(t)
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"main\"\n")
	h.Apply()
	addr := resource.Addr("git", "~/r")
	old := h.Attrs("git:~/r")
	oldHead := old.String("commit")
	o.commit("a.txt", "3")
	gitCmd(t, o.work, "push", "-q", "origin", "main")
	e, err := h.Engine()
	if err != nil {
		t.Fatal(err)
	}
	if err := (git.New()).Upgrade(context.Background(), e.RT, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.Save(e.RT.State, modtest.Time); err != nil {
		t.Fatal(err)
	}
	h.Setup = func(rt *modules.Runtime) { rt.Generation = map[resource.Address]resource.Attrs{addr: old} }
	if s := modtest.Summary(h.Plan()); !strings.Contains(s, "update git:~/r") {
		t.Fatalf("rollback must move the branch back:\n%s", s)
	}
	h.Apply()
	if head(t, h.HomePath("r")) != oldHead {
		t.Fatal("HEAD not restored")
	}
	if br := gitCmd(t, h.HomePath("r"), "symbolic-ref", "--short", "HEAD"); br != "main" {
		t.Fatalf("rollback must stay on the branch, got %s", br)
	}
	if s := modtest.Summary(h.Plan()); s != "" {
		t.Fatalf("rollback must converge:\n%s", s)
	}
	h.Setup = nil
	modtest.WriteFile(t, filepath.Join(h.HomePath("r"), "local.txt"), "x")
	gitCmd(t, h.HomePath("r"), "add", "local.txt")
	gitCmd(t, h.HomePath("r"), "commit", "-q", "-m", "local")
	h.Setup = func(rt *modules.Runtime) { rt.Generation = map[resource.Address]resource.Attrs{addr: old} }
	if p := h.Plan(); len(p.Blocked()) != 1 || !strings.Contains(p.Blocked()[0].Blocked, "on no remote") {
		t.Fatalf("an unpushed commit must block the rollback: %v", modtest.Summary(p))
	}
}

func TestShallowTagCloneSwitchesToBranch(t *testing.T) {
	o := newOrigin(t)
	h := harness(t)
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"v1\"\n    depth: 1\n")
	h.Apply()
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"main\"\n    depth: 1\n")
	h.Apply()
	r := h.HomePath("r")
	if head(t, r) != o.rev("main") || gitCmd(t, r, "rev-parse", "--abbrev-ref", "main@{upstream}") != "origin/main" {
		t.Fatal("not on main tracking origin/main")
	}
	if s := modtest.Summary(h.Plan()); s != "" {
		t.Fatalf("switch must converge:\n%s", s)
	}
	newHead := o.commit("a.txt", "3")
	gitCmd(t, o.work, "push", "-q", "origin", "main")
	e, err := h.Engine()
	if err != nil {
		t.Fatal(err)
	}
	if err := (git.New()).Upgrade(context.Background(), e.RT, nil); err != nil {
		t.Fatal(err)
	}
	if head(t, r) != newHead {
		t.Fatal("shallow branch clone not fast-forwarded")
	}
}

func TestSwitchKeepsLocalCommits(t *testing.T) {
	o := newOrigin(t)
	h := harness(t)
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"v1\"\n")
	h.Apply()
	r := h.HomePath("r")
	gitCmd(t, r, "branch", "-q", "main", "v1")
	modtest.WriteFile(t, filepath.Join(r, "w.txt"), "wip")
	gitCmd(t, r, "add", "w.txt")
	gitCmd(t, r, "commit", "-qm", "wip")
	gitCmd(t, r, "branch", "-qf", "main", "HEAD")
	gitCmd(t, r, "checkout", "-q", "--detach", o.rev("v1"))
	local := gitCmd(t, r, "rev-parse", "main")
	h.Spec("git:\n  ~/r:\n    repo: \"" + o.url() + "\"\n    ref: \"main\"\n")
	p, err := h.ApplyErr()
	if err == nil && len(p.Blocked()) == 0 {
		t.Fatal("switching onto a branch with local commits must fail")
	}
	if gitCmd(t, r, "rev-parse", "main") != local {
		t.Fatal("local commits on main were dropped")
	}
}
