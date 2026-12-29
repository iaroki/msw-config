package files_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/modules"
	"msw/internal/modules/files"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
)

type fakeSecrets struct {
	key     bool
	hmacKey []byte
	added   []string
}

func (s *fakeSecrets) IsSops(_ string, data []byte) bool {
	return bytes.HasPrefix(data, []byte("SOPS:"))
}

func (s *fakeSecrets) DecryptFile(_ string, data []byte) ([]byte, error) {
	if !s.key {
		return nil, fmt.Errorf("%w: no age identity matches", spec.ErrNoKey)
	}
	return hex.DecodeString(strings.TrimSpace(string(data[len("SOPS:"):])))
}

func (s *fakeSecrets) HMAC(data []byte) (string, bool) {
	if s.hmacKey == nil {
		return "", false
	}
	mac := hmac.New(sha256.New, s.hmacKey)
	mac.Write(data)
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil)), true
}

func (s *fakeSecrets) AddSensitive(v string) { s.added = append(s.added, v) }

func encrypt(plain string) string { return "SOPS:" + hex.EncodeToString([]byte(plain)) + "\n" }

type prompter struct {
	answers []string
	asked   []string
	options [][]string
}

func (p *prompter) Confirm(string, bool) (bool, error) { return true, nil }

func (p *prompter) Choose(msg string, options []string, _ string) (string, error) {
	p.asked = append(p.asked, msg)
	p.options = append(p.options, options)
	if len(p.answers) == 0 {
		return "", errors.New("no answer")
	}
	a := p.answers[0]
	p.answers = p.answers[1:]
	return a, nil
}

type harness struct {
	t       *testing.T
	repo    string
	home    string
	sys     string
	fake    *runner.Fake
	store   *state.Store
	secrets *fakeSecrets
	mopts   modules.Options
	out     bytes.Buffer
	facts   facts.Facts
	owner   string
	group   string
	tmps    []string
}

func newHarness(t *testing.T) *harness {
	root := t.TempDir()
	h := &harness{
		t:       t,
		repo:    filepath.Join(root, "repo"),
		home:    filepath.Join(root, "home"),
		sys:     filepath.Join(root, "sys"),
		fake:    &runner.Fake{},
		secrets: &fakeSecrets{key: true, hmacKey: []byte("machine-key")},
	}
	for _, d := range []string{h.repo, h.home, h.sys} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.facts = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Hostname: "debian", User: "tester", Home: h.home, SystemPM: "apt", MachineID: "sha256:m"}
	h.store = &state.Store{Path: filepath.Join(h.repo, "debian.state.yaml")}
	h.owner, h.group = probeOwner(t, h.sys)
	h.wire()
	return h
}

func probeOwner(t *testing.T, dir string) (string, string) {
	p := filepath.Join(dir, ".probe")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(p) //nolint:errcheck
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	u := strconv.FormatUint(uint64(st.Uid), 10)
	if x, err := user.LookupId(u); err == nil {
		u = x.Username
	}
	g := strconv.FormatUint(uint64(st.Gid), 10)
	if x, err := user.LookupGroupId(g); err == nil {
		g = x.Name
	}
	return u, g
}

// wire makes the fake runner act on files under the fake system root, like the real commands would.
func (h *harness) wire() {
	under := func(p string) bool { return strings.HasPrefix(p, h.sys+string(os.PathSeparator)) }
	h.fake.OnFunc("install", func(c runner.Cmd) (runner.Output, error) {
		a := c.Argv
		src, dst := a[len(a)-2], a[len(a)-1]
		fi, err := os.Stat(src)
		if err != nil {
			return runner.Output{}, err
		}
		di, err := os.Stat(filepath.Dir(src))
		if err != nil {
			return runner.Output{}, err
		}
		h.tmps = append(h.tmps, fmt.Sprintf("%s %04o %04o", src, fi.Mode().Perm(), di.Mode().Perm()))
		if !under(dst) {
			return runner.Output{}, nil
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return runner.Output{}, err
		}
		mode, _ := strconv.ParseUint(a[3], 8, 32)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return runner.Output{}, err
		}
		_ = os.Remove(dst)
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return runner.Output{}, err
		}
		return runner.Output{}, os.Chmod(dst, fs.FileMode(mode))
	})
	h.fake.OnFunc("cp -a", func(c runner.Cmd) (runner.Output, error) {
		src, dst := c.Argv[2], c.Argv[3]
		if !under(dst) {
			return runner.Output{}, nil
		}
		fi, err := os.Lstat(src)
		if err != nil {
			return runner.Output{}, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			t, err := os.Readlink(src)
			if err != nil {
				return runner.Output{}, err
			}
			return runner.Output{}, os.Symlink(t, dst)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return runner.Output{}, err
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return runner.Output{}, err
		}
		return runner.Output{}, os.Chmod(dst, fi.Mode().Perm())
	})
	h.fake.OnFunc("mv -f", func(c runner.Cmd) (runner.Output, error) {
		if !under(c.Argv[3]) {
			return runner.Output{}, nil
		}
		return runner.Output{}, os.Rename(c.Argv[2], c.Argv[3])
	})
	h.fake.OnFunc("rm -f", func(c runner.Cmd) (runner.Output, error) {
		if !under(c.Argv[2]) {
			return runner.Output{}, nil
		}
		return runner.Output{}, os.Remove(c.Argv[2])
	})
	h.fake.OnFunc("chmod", func(c runner.Cmd) (runner.Output, error) {
		if !under(c.Argv[2]) {
			return runner.Output{}, nil
		}
		mode, _ := strconv.ParseUint(c.Argv[1], 8, 32)
		return runner.Output{}, os.Chmod(c.Argv[2], fs.FileMode(mode))
	})
}

func (h *harness) write(rel, body string) string {
	h.t.Helper()
	p := filepath.Join(h.repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) spec(body string) {
	h.t.Helper()
	h.write("debian.yaml", "---\nkind: \"spec\"\nversion: 1\n"+body)
}

func (h *harness) engine() *engine.Engine {
	h.t.Helper()
	s, err := spec.Load(context.Background(), filepath.Join(h.repo, "debian.yaml"), spec.Options{Facts: h.facts})
	if err != nil {
		h.t.Fatal(err)
	}
	st, err := h.store.Load("debian.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	rt := &modules.Runtime{Facts: h.facts, Spec: s, Run: h.fake, State: st, Opts: h.mopts, Secrets: h.secrets}
	m := files.New()
	m.Out = &h.out
	return &engine.Engine{RT: rt, Modules: []modules.Module{m}, State: st}
}

func (h *harness) plan() (*engine.Engine, *engine.Plan) {
	h.t.Helper()
	e := h.engine()
	p, err := e.Plan(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return e, p
}

func (h *harness) apply() *engine.Plan {
	h.t.Helper()
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := rep.Err(); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) idempotent() {
	h.t.Helper()
	if _, p := h.plan(); p.HasChanges() {
		h.t.Fatalf("not idempotent: %s", summary(p))
	}
}

func (h *harness) state(dest string) resource.Attrs {
	h.t.Helper()
	st, err := h.store.Load("debian.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	a, _ := st.Get(resource.Addr("files", dest))
	return a
}

func (h *harness) home_(rel string) string { return filepath.Join(h.home, filepath.FromSlash(rel)) }

func summary(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		s := string(c.Action) + " " + c.Addr.String()
		if c.Blocked != "" {
			s += " [blocked]"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

func change(t *testing.T, p *engine.Plan, dest string) *resource.Change {
	t.Helper()
	c := p.ByAddr[resource.Addr("files", dest)]
	if c == nil {
		t.Fatalf("no change for %s; plan: %s", dest, summary(p))
	}
	return c
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func perm(t *testing.T, p string) string {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%04o", fi.Mode().Perm())
}

func shaHex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestCreateAdoptIdempotent(t *testing.T) {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "export EDITOR=nvim\n")
	h.write("files/vimrc", "set nu\n")
	if err := os.WriteFile(h.home_(".vimrc"), []byte("set nu\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n    files/vimrc: \"~/.vimrc\"\n")
	p := h.apply()
	if got := summary(p); got != "adopt files:~/.vimrc; create files:~/.zshrc" {
		t.Fatalf("plan: %s", got)
	}
	if got := read(t, h.home_(".zshrc")); got != "export EDITOR=nvim\n" {
		t.Fatalf("content: %q", got)
	}
	if got := perm(t, h.home_(".zshrc")); got != "0644" {
		t.Fatalf("mode: %s", got)
	}
	st := h.state("~/.zshrc")
	if st.String("method") != "copy" || st.String("src") != "files/zsh/zshrc" || st.String("sha256") != shaHex("export EDITOR=nvim\n") || st.String("mode") != "0644" {
		t.Fatalf("state: %v", st)
	}
	if st := h.state("~/.vimrc"); st.String("sha256") != shaHex("set nu\n") || st.String("backup") != "" {
		t.Fatalf("adopted state: %v", st)
	}
	h.idempotent()
}

func TestTakeoverBackupAndRestore(t *testing.T) {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "new\n")
	if err := os.WriteFile(h.home_(".zshrc"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n")
	p := h.apply()
	c := change(t, p, "~/.zshrc")
	if c.Label != "adopt+update" || !strings.Contains(c.Detail, "~/.zshrc.msw-orig") {
		t.Fatalf("takeover: %s %q", c.Label, c.Detail)
	}
	if read(t, h.home_(".zshrc.msw-orig")) != "old\n" || perm(t, h.home_(".zshrc.msw-orig")) != "0600" {
		t.Fatal("backup does not hold the original")
	}
	if read(t, h.home_(".zshrc")) != "new\n" || perm(t, h.home_(".zshrc")) != "0644" {
		t.Fatal("dest not converged")
	}
	if got := h.state("~/.zshrc").String("backup"); got != "~/.zshrc.msw-orig" {
		t.Fatalf("backup in state: %q", got)
	}
	h.idempotent()

	h.spec("")
	p = h.apply()
	if c := change(t, p, "~/.zshrc"); c.Action != resource.Delete || c.Label != "restore" {
		t.Fatalf("removal: %s %s", c.Action, c.Label)
	}
	if read(t, h.home_(".zshrc")) != "old\n" {
		t.Fatal("original not restored")
	}
	if _, err := os.Lstat(h.home_(".zshrc.msw-orig")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("backup still present")
	}
	if st := h.state("~/.zshrc"); st != nil {
		t.Fatalf("still in state: %v", st)
	}
}

func TestTakeoverBlockedByExistingBackup(t *testing.T) {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "new\n")
	for _, f := range []string{".zshrc", ".zshrc.msw-orig"} {
		if err := os.WriteFile(h.home_(f), []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n")
	_, p := h.plan()
	if c := change(t, p, "~/.zshrc"); !strings.Contains(c.Blocked, "already exists") {
		t.Fatalf("blocked: %q", c.Blocked)
	}
}

func TestDeleteWithoutBackup(t *testing.T) {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "v1\n")
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n")
	h.apply()
	h.spec("")
	p := h.apply()
	if c := change(t, p, "~/.zshrc"); c.Action != resource.Delete || c.Label != "delete" {
		t.Fatalf("removal: %s %s", c.Action, c.Label)
	}
	if _, err := os.Lstat(h.home_(".zshrc")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("file not deleted")
	}
}

func TestDriftRecreateAndRevert(t *testing.T) {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "v1\n")
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n")
	h.apply()

	if err := os.Remove(h.home_(".zshrc")); err != nil {
		t.Fatal(err)
	}
	p := h.apply()
	if c := change(t, p, "~/.zshrc"); c.Action != resource.Recreate || !c.Drift {
		t.Fatalf("missing file: %s drift=%v", c.Action, c.Drift)
	}
	if read(t, h.home_(".zshrc")) != "v1\n" {
		t.Fatal("not recreated")
	}

	if err := os.WriteFile(h.home_(".zshrc"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p = h.apply()
	c := change(t, p, "~/.zshrc")
	if c.Action != resource.Update || !c.Drift || c.Conflict || !strings.Contains(c.Detail, "drift") || !strings.Contains(c.Detail, "+1 -1 lines") {
		t.Fatalf("edited file: %s drift=%v conflict=%v %q", c.Action, c.Drift, c.Conflict, c.Detail)
	}
	if read(t, h.home_(".zshrc")) != "v1\n" {
		t.Fatal("not reverted")
	}
	h.idempotent()
}

func TestChmodOnly(t *testing.T) {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "v1\n")
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n")
	h.apply()
	if err := os.Chmod(h.home_(".zshrc"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := h.apply()
	c := change(t, p, "~/.zshrc")
	if c.Label != "chmod" || !c.Drift || c.Detail != "mode 0600 -> 0644" {
		t.Fatalf("chmod drift: %s drift=%v %q", c.Label, c.Drift, c.Detail)
	}
	if perm(t, h.home_(".zshrc")) != "0644" {
		t.Fatal("mode not restored")
	}

	h.spec("files:\n  user:\n    files/zsh/zshrc:\n      dest: \"~/.zshrc\"\n      mode: \"0600\"\n")
	p = h.apply()
	if c := change(t, p, "~/.zshrc"); c.Label != "chmod" || c.Drift {
		t.Fatalf("spec mode change: %s drift=%v", c.Label, c.Drift)
	}
	if perm(t, h.home_(".zshrc")) != "0600" || h.state("~/.zshrc").String("mode") != "0600" {
		t.Fatal("mode not applied")
	}
	h.idempotent()
}

func conflictSetup(t *testing.T) *harness {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "v1\n")
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n")
	h.apply()
	if err := os.WriteFile(h.home_(".zshrc"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.write("files/zsh/zshrc", "v2\n")
	return h
}

func TestConflictFail(t *testing.T) {
	h := conflictSetup(t)
	e, p := h.plan()
	c := change(t, p, "~/.zshrc")
	if !c.Conflict || !strings.Contains(c.Blocked, "--on-conflict") {
		t.Fatalf("conflict: %v %q", c.Conflict, c.Blocked)
	}
	if _, err := e.Apply(context.Background(), p, h.store, nil, nil); !errors.Is(err, engine.ErrBlocked) {
		t.Fatalf("apply: %v", err)
	}
	if read(t, h.home_(".zshrc")) != "local\n" {
		t.Fatal("blocked conflict touched the file")
	}
}

func TestConflictKeep(t *testing.T) {
	h := conflictSetup(t)
	h.mopts.OnConflict = "keep"
	p := h.apply()
	c := change(t, p, "~/.zshrc")
	if !c.Conflict || c.Action != resource.Noop || c.Detail != "kept local edit" {
		t.Fatalf("keep: %v %s %q", c.Conflict, c.Action, c.Detail)
	}
	if read(t, h.home_(".zshrc")) != "local\n" {
		t.Fatal("keep overwrote the file")
	}
	if h.state("~/.zshrc").String("sha256") != shaHex("v1\n") {
		t.Fatal("keep changed the state")
	}
}

func TestConflictOverwrite(t *testing.T) {
	h := conflictSetup(t)
	h.mopts.OnConflict = "overwrite"
	p := h.apply()
	if c := change(t, p, "~/.zshrc"); !c.Conflict || c.Action != resource.Update || c.Blocked != "" {
		t.Fatalf("overwrite: %v %s %q", c.Conflict, c.Action, c.Blocked)
	}
	if read(t, h.home_(".zshrc")) != "v2\n" || h.state("~/.zshrc").String("sha256") != shaHex("v2\n") {
		t.Fatal("overwrite did not converge")
	}
	h.mopts.OnConflict = ""
	h.idempotent()
}

func TestConflictInteractive(t *testing.T) {
	h := conflictSetup(t)
	pr := &prompter{answers: []string{"diff", "overwrite"}}
	h.mopts.Interactive, h.mopts.Prompt = true, pr
	_, p := h.plan()
	if c := change(t, p, "~/.zshrc"); !c.Conflict || c.Action != resource.Update || c.Label != "resolve" || c.Blocked != "" || len(pr.asked) != 0 {
		t.Fatalf("plan: %+v, asked %v", c, pr.asked)
	}
	h.apply()
	if len(pr.asked) != 2 {
		t.Fatalf("asked %d times", len(pr.asked))
	}
	out := h.out.String()
	if !strings.Contains(out, "-local\n") || !strings.Contains(out, "+v2\n") {
		t.Fatalf("diff output: %q", out)
	}
	if read(t, h.home_(".zshrc")) != "v2\n" {
		t.Fatal("overwrite not applied")
	}
}

func TestConflictPull(t *testing.T) {
	h := conflictSetup(t)
	pr := &prompter{answers: []string{"pull"}}
	h.mopts.Interactive, h.mopts.Prompt = true, pr
	p := h.apply()
	if got := strings.Join(pr.options[0], ","); got != "overwrite,keep,diff,pull" {
		t.Fatalf("options: %s", got)
	}
	if c := change(t, p, "~/.zshrc"); c.Label != "resolve" || !c.Conflict {
		t.Fatalf("pull: %s conflict=%v", c.Label, c.Conflict)
	}
	if read(t, h.home_(".zshrc")) != "local\n" || read(t, filepath.Join(h.repo, "files/zsh/zshrc")) != "local\n" {
		t.Fatal("live file not copied back to the source")
	}
	if h.state("~/.zshrc").String("sha256") != shaHex("local\n") {
		t.Fatal("state does not record the pulled content")
	}
	h.mopts.Interactive, h.mopts.Prompt = false, nil
	h.idempotent()
}

func TestConflictPullNotOfferedForTemplates(t *testing.T) {
	h := newHarness(t)
	h.write("files/gitconfig.tmpl", "v1\n")
	h.spec("files:\n  user:\n    files/gitconfig.tmpl:\n      dest: \"~/.gitconfig\"\n      method: \"template\"\n")
	h.apply()
	if err := os.WriteFile(h.home_(".gitconfig"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.write("files/gitconfig.tmpl", "v2\n")
	pr := &prompter{answers: []string{"keep"}}
	h.mopts.Interactive, h.mopts.Prompt = true, pr
	h.apply()
	if got := strings.Join(pr.options[0], ","); got != "overwrite,keep,diff" {
		t.Fatalf("options: %s", got)
	}
	if read(t, h.home_(".gitconfig")) != "local\n" || h.state("~/.gitconfig").String("sha256") != shaHex("v1\n") {
		t.Fatal("keep changed the file or the state")
	}
}

func TestConflictWithoutPrompt(t *testing.T) {
	h := conflictSetup(t)
	h.mopts.Interactive = true
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil || rep.Err() == nil || !strings.Contains(rep.Err().Error(), "no terminal to ask") {
		t.Fatalf("apply: %v %v", err, rep.Err())
	}
	if read(t, h.home_(".zshrc")) != "local\n" {
		t.Fatal("unresolved conflict touched the file")
	}
}

func TestSymlink(t *testing.T) {
	h := newHarness(t)
	src := h.write("files/alacritty/alacritty.toml", "font = 12\n")
	link := h.home_(".config/alacritty/alacritty.toml")
	body := "files:\n  user:\n    files/alacritty/alacritty.toml:\n      dest: \"~/.config/alacritty/alacritty.toml\"\n      method: \"symlink\"\n"
	h.spec(body)
	p := h.apply()
	if c := change(t, p, "~/.config/alacritty/alacritty.toml"); c.Action != resource.Create || c.Detail != "symlink -> "+src {
		t.Fatalf("create: %s %q", c.Action, c.Detail)
	}
	if got, err := os.Readlink(link); err != nil || got != src {
		t.Fatalf("link: %q %v", got, err)
	}
	if st := h.state("~/.config/alacritty/alacritty.toml"); st.String("method") != "symlink" || st.String("target") != src {
		t.Fatalf("state: %v", st)
	}
	h.idempotent()

	h.spec("")
	h.apply()
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("our symlink was not removed")
	}

	h.spec(body)
	h.apply()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/elsewhere", link); err != nil {
		t.Fatal(err)
	}
	h.spec("")
	p = h.apply()
	if c := change(t, p, "~/.config/alacritty/alacritty.toml"); c.Action != resource.Forget || !strings.Contains(c.Detail, "left in place") {
		t.Fatalf("foreign link: %s %q", c.Action, c.Detail)
	}
	if got, _ := os.Readlink(link); got != "/elsewhere" {
		t.Fatalf("foreign link touched: %q", got)
	}
	if st := h.state("~/.config/alacritty/alacritty.toml"); st != nil {
		t.Fatalf("still in state: %v", st)
	}
}

func TestSymlinkTakeover(t *testing.T) {
	h := newHarness(t)
	src := h.write("files/vimrc", "set nu\n")
	if err := os.WriteFile(h.home_(".vimrc"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.spec("files:\n  user:\n    files/vimrc:\n      dest: \"~/.vimrc\"\n      method: \"symlink\"\n")
	h.apply()
	if got, _ := os.Readlink(h.home_(".vimrc")); got != src {
		t.Fatalf("link: %q", got)
	}
	if read(t, h.home_(".vimrc.msw-orig")) != "mine\n" {
		t.Fatal("original not backed up")
	}
	h.spec("")
	h.apply()
	if read(t, h.home_(".vimrc")) != "mine\n" {
		t.Fatal("original not restored")
	}
}

func TestTemplate(t *testing.T) {
	h := newHarness(t)
	t.Setenv("MSW_FILES_TEST", "hi")
	h.write("files/git/gitconfig.tmpl", "[user]\n\tname = {{ .Vars.user }}\n# {{ .Facts.Hostname }} {{ env \"MSW_FILES_TEST\" }} {{ .Env.MSW_FILES_TEST }}\n")
	h.spec("vars:\n  user: \"max\"\nfiles:\n  user:\n    files/git/gitconfig.tmpl:\n      dest: \"~/.gitconfig\"\n      method: \"template\"\n")
	h.apply()
	if got := read(t, h.home_(".gitconfig")); got != "[user]\n\tname = max\n# debian hi hi\n" {
		t.Fatalf("rendered: %q", got)
	}
	if st := h.state("~/.gitconfig"); st.String("method") != "template" || st.String("sha256") != shaHex(read(t, h.home_(".gitconfig"))) {
		t.Fatalf("state: %v", st)
	}
	h.idempotent()

	h.write("files/git/gitconfig.tmpl", "{{ .Vars.nope }}\n")
	_, err := h.engine().Plan(context.Background())
	if err == nil || !strings.Contains(err.Error(), `map has no entry for key "nope"`) {
		t.Fatalf("missing key: %v", err)
	}
}

func TestDirectoryExpansion(t *testing.T) {
	h := newHarness(t)
	h.write("files/alacritty/alacritty.toml", "a\n")
	h.write("files/alacritty/themes/dark.toml", "b\n")
	h.write("files/alacritty/README.md", "docs\n")
	h.write("files/alacritty/cache/x", "x\n")
	h.write("files/alacritty/.git/config", "git\n")
	run := h.write("files/alacritty/bin/run.sh", "#!/bin/sh\n")
	if err := os.Chmod(run, 0o755); err != nil {
		t.Fatal(err)
	}
	h.spec("files:\n  user:\n    files/alacritty/:\n      dest: \"~/.config/alacritty/\"\n      ignore:\n        - \"*.md\"\n        - \"cache/\"\n")
	p := h.apply()
	want := "create files:~/.config/alacritty/alacritty.toml; create files:~/.config/alacritty/bin/run.sh; create files:~/.config/alacritty/themes/dark.toml"
	if got := summary(p); got != want {
		t.Fatalf("plan:\n got %s\nwant %s", got, want)
	}
	if read(t, h.home_(".config/alacritty/themes/dark.toml")) != "b\n" || perm(t, h.home_(".config/alacritty/bin/run.sh")) != "0755" {
		t.Fatal("expanded files not written")
	}
	if got := h.state("~/.config/alacritty/themes/dark.toml").String("src"); got != "files/alacritty/themes/dark.toml" {
		t.Fatalf("src: %q", got)
	}
	h.idempotent()
}

func TestSingleFileIntoDestDir(t *testing.T) {
	h := newHarness(t)
	h.write("files/app.conf.tmpl", "user={{ .Facts.User }}\n")
	h.write("files/netrc.sops", encrypt("machine x\n"))
	h.write("files/plain.txt", "p\n")
	h.spec("files:\n  user:\n    files/app.conf.tmpl:\n      dest: \"~/.config/app/\"\n      method: \"template\"\n    files/netrc.sops: \"~/secrets/\"\n    files/plain.txt: \"~/docs/\"\n")
	p := h.apply()
	want := "create files:~/.config/app/app.conf; create files:~/docs/plain.txt; create files:~/secrets/netrc"
	if got := summary(p); got != want {
		t.Fatalf("plan:\n got %s\nwant %s", got, want)
	}
	if read(t, h.home_(".config/app/app.conf")) != "user=tester\n" || read(t, h.home_("secrets/netrc")) != "machine x\n" {
		t.Fatal("files not written")
	}
}

func TestSystemScope(t *testing.T) {
	h := newHarness(t)
	h.write("files/keyd/default.conf", "[ids]\n*\n")
	h.write("files/keyd/other.conf", "[main]\n")
	d1 := filepath.Join(h.sys, "etc/keyd/default.conf")
	d2 := filepath.Join(h.sys, "etc/keyd/other.conf")
	entry := func(src, dest, extra string) string {
		return fmt.Sprintf("    %s:\n      dest: %q\n      owner: %q\n      group: %q\n      on_change: \"systemctl restart keyd\"\n%s", src, dest, h.owner, h.group, extra)
	}
	both := "files:\n  system:\n" + entry("files/keyd/default.conf", d1, "") + entry("files/keyd/other.conf", d2, "      mode: \"0640\"\n")
	h.spec(both)
	h.apply()
	og := " -o " + h.owner + " -g " + h.group + " "
	muts := h.fake.Mutations()
	if len(muts) != 3 || !strings.HasPrefix(muts[0], "sudo install -D -m 0644"+og) || !strings.HasSuffix(muts[0], " "+d1) ||
		!strings.HasPrefix(muts[1], "sudo install -D -m 0640"+og) || !strings.HasSuffix(muts[1], " "+d2) ||
		muts[2] != "sudo sh -c 'systemctl restart keyd'" {
		t.Fatalf("commands:\n%s", strings.Join(muts, "\n"))
	}
	for _, tm := range h.tmps {
		f := strings.Fields(tm)
		if f[1] != "0600" || f[2] != "0700" {
			t.Fatalf("temp file modes: %s", tm)
		}
		if _, err := os.Stat(f[0]); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("temp file left behind: %s", f[0])
		}
	}
	if read(t, d1) != "[ids]\n*\n" || perm(t, d2) != "0640" {
		t.Fatal("system files not installed")
	}
	if st := h.state(d1); st.String("owner") != h.owner || st.String("group") != h.group || st.String("on_change") != "systemctl restart keyd" {
		t.Fatalf("state: %v", st)
	}
	h.idempotent()

	h.fake.Reset()
	if err := os.Chmod(d2, 0o600); err != nil {
		t.Fatal(err)
	}
	p := h.apply()
	if c := change(t, p, d2); c.Label != "chmod" || !c.Drift {
		t.Fatalf("chmod: %s drift=%v", c.Label, c.Drift)
	}
	if got := strings.Join(h.fake.Mutations(), "\n"); got != "sudo chmod 0640 "+d2+"\nsudo sh -c 'systemctl restart keyd'" {
		t.Fatalf("chmod commands:\n%s", got)
	}

	h.fake.Reset()
	h.spec("files:\n  system:\n" + entry("files/keyd/default.conf", d1, ""))
	h.apply()
	if got := strings.Join(h.fake.Mutations(), "\n"); got != "sudo rm -f "+d2+"\nsudo sh -c 'systemctl restart keyd'" {
		t.Fatalf("delete commands:\n%s", got)
	}
	if _, err := os.Stat(d2); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("system file not deleted")
	}
}

func TestSystemDefaultsArgv(t *testing.T) {
	h := newHarness(t)
	h.write("files/keyd/default.conf", "[ids]\n")
	dest := "/etc/msw-files-test-nonexistent/default.conf"
	h.spec("files:\n  system:\n    files/keyd/default.conf: \"" + dest + "\"\n")
	p := h.apply()
	if c := change(t, p, dest); c.Detail != "copy 0644 root:root" {
		t.Fatalf("detail: %q", c.Detail)
	}
	muts := h.fake.Mutations()
	prefix := "sudo install -D -m 0644 -o root -g root " + filepath.Join(os.TempDir(), "msw-files-")
	if len(muts) != 1 || !strings.HasPrefix(muts[0], prefix) || !strings.HasSuffix(muts[0], "/content "+dest) {
		t.Fatalf("commands: %v", muts)
	}
}

func TestSystemTakeoverAndRestore(t *testing.T) {
	h := newHarness(t)
	h.write("files/keyd/default.conf", "new\n")
	dest := filepath.Join(h.sys, "etc/keyd/default.conf")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.spec(fmt.Sprintf("files:\n  system:\n    files/keyd/default.conf:\n      dest: %q\n      owner: %q\n      group: %q\n", dest, h.owner, h.group))
	h.apply()
	muts := h.fake.Mutations()
	if len(muts) != 2 || muts[0] != "sudo cp -a "+dest+" "+dest+".msw-orig" || !strings.HasPrefix(muts[1], "sudo install -D") {
		t.Fatalf("commands:\n%s", strings.Join(muts, "\n"))
	}
	if read(t, dest+".msw-orig") != "old\n" || read(t, dest) != "new\n" || h.state(dest).String("backup") != dest+".msw-orig" {
		t.Fatal("takeover did not back up")
	}
	h.fake.Reset()
	h.spec("")
	h.apply()
	if got := strings.Join(h.fake.Mutations(), "\n"); got != "sudo mv -f "+dest+".msw-orig "+dest {
		t.Fatalf("restore commands: %s", got)
	}
	if read(t, dest) != "old\n" {
		t.Fatal("not restored")
	}
}

func TestFailedTakeoverKeepsBackup(t *testing.T) {
	h := newHarness(t)
	h.write("files/keyd/default.conf", "new\n")
	dest := filepath.Join(h.sys, "etc/keyd/default.conf")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.spec(fmt.Sprintf("files:\n  system:\n    files/keyd/default.conf:\n      dest: %q\n      owner: %q\n      group: %q\n", dest, h.owner, h.group))
	h.fake.Fail("install", 1, "install: cannot create regular file\n")
	e, p := h.plan()
	if rep, err := e.Apply(context.Background(), p, h.store, nil, nil); err != nil || rep.Failed != 1 {
		t.Fatalf("apply: %v %+v", err, rep)
	}
	st := h.state(dest)
	if st.String("backup") != dest+".msw-orig" || st.String("owner") != h.owner || st.String("sha256") != "" {
		t.Fatalf("state after the failed write: %v", st)
	}
	h.wire()
	p = h.apply()
	if c := change(t, p, dest); c.Action != resource.Update || c.Label != "update" || c.Drift || c.Conflict {
		t.Fatalf("retry: %+v", c)
	}
	if read(t, dest) != "new\n" || h.state(dest).String("backup") != dest+".msw-orig" {
		t.Fatal("retry did not converge")
	}
	h.spec("")
	h.apply()
	if read(t, dest) != "old\n" {
		t.Fatal("original not restored")
	}
}

func TestOnChangeFailureKeepsState(t *testing.T) {
	h := newHarness(t)
	h.write("files/a", "a\n")
	h.spec("files:\n  user:\n    files/a:\n      dest: \"~/a\"\n      on_change: \"reload\"\n")
	h.fake.Fail("sh -c reload", 1, "reload failed\n")
	e, p := h.plan()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil || rep.Failed != 1 || !strings.Contains(rep.Err().Error(), `files:~/a: on_change "reload"`) {
		t.Fatalf("apply: %v %v", err, rep.Err())
	}
	if h.state("~/a").String("sha256") != shaHex("a\n") {
		t.Fatal("written file not recorded")
	}
}

func TestSystemChown(t *testing.T) {
	h := newHarness(t)
	h.write("files/app.conf", "x=1\n")
	dest := filepath.Join(h.sys, "etc/app.conf")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("x=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.spec(fmt.Sprintf("files:\n  system:\n    files/app.conf: %q\n", dest))
	p := h.apply()
	if c := change(t, p, dest); c.Label != "chown" || c.Detail != "owner "+h.owner+":"+h.group+" -> root:root (adopt)" {
		t.Fatalf("chown: %s %q", c.Label, c.Detail)
	}
	if got := strings.Join(h.fake.Mutations(), "\n"); got != "sudo chown root:root "+dest {
		t.Fatalf("commands: %q", got)
	}
}

func TestInlineContent(t *testing.T) {
	h := newHarness(t)
	h.spec("files:\n  user:\n    motd:\n      dest: \"~/.motd\"\n      content: \"hello {{ .Facts.User }}\\n\"\n      method: \"template\"\n")
	h.apply()
	if got := read(t, h.home_(".motd")); got != "hello tester\n" {
		t.Fatalf("content: %q", got)
	}
	h.idempotent()
}

func TestSystemSudoRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything directly")
	}
	for _, tc := range []struct{ os, stat, out string }{
		{"linux", "stat -c %a:%U:%G:%F", "640:root:root:regular file\n"},
		{"darwin", "stat -f %Mp%Lp:%Su:%Sg:%HT", "0640:root:wheel:Regular File\n"},
	} {
		t.Run(tc.os, func(t *testing.T) {
			h := newHarness(t)
			h.facts.OS = tc.os
			locked := filepath.Join(h.sys, "locked")
			dest := filepath.Join(locked, "app.conf")
			if err := os.MkdirAll(locked, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dest, []byte("x=1\n"), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
			h.fake.On(tc.stat+" "+dest, tc.out)
			h.fake.On("cat "+dest, "x=1\n")
			h.write("files/app.conf", "x=1\n")
			h.spec(fmt.Sprintf("files:\n  system:\n    files/app.conf:\n      dest: %q\n      mode: \"0640\"\n", dest))
			_, p := h.plan()
			if got := summary(p); got != "adopt files:"+dest {
				t.Fatalf("plan: %s", got)
			}
			cmds := strings.Join(h.fake.Commands(), "\n")
			if !strings.Contains(cmds, "sudo "+tc.stat+" "+dest) || !strings.Contains(cmds, "sudo cat "+dest) {
				t.Fatalf("commands:\n%s", cmds)
			}
		})
	}
}

func TestSystemTakeoverKeepsSymlink(t *testing.T) {
	h := newHarness(t)
	h.write("files/resolv.conf", "nameserver 1.1.1.1\n")
	dest := filepath.Join(h.sys, "etc/resolv.conf")
	stub := filepath.Join(h.sys, "run/stub-resolv.conf")
	if err := os.MkdirAll(filepath.Dir(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stub, []byte("nameserver 127.0.0.53\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stub, dest); err != nil {
		t.Fatal(err)
	}
	h.spec(fmt.Sprintf("files:\n  system:\n    files/resolv.conf:\n      dest: %q\n      owner: %q\n      group: %q\n", dest, h.owner, h.group))
	h.apply()
	if got, err := os.Readlink(dest + ".msw-orig"); err != nil || got != stub {
		t.Fatalf("backup is not the original symlink: %q %v", got, err)
	}
	if read(t, dest) != "nameserver 1.1.1.1\n" || read(t, stub) != "nameserver 127.0.0.53\n" {
		t.Fatal("takeover wrote through the symlink")
	}
	h.spec("")
	h.apply()
	if got, err := os.Readlink(dest); err != nil || got != stub {
		t.Fatalf("symlink not restored: %q %v", got, err)
	}
}

func TestMethodChange(t *testing.T) {
	h := newHarness(t)
	src := h.write("files/vimrc", "set nu\n")
	copySpec := "files:\n  user:\n    files/vimrc: \"~/.vimrc\"\n"
	linkSpec := "files:\n  user:\n    files/vimrc:\n      dest: \"~/.vimrc\"\n      method: \"symlink\"\n"
	h.spec(copySpec)
	h.apply()

	h.spec(linkSpec)
	p := h.apply()
	if c := change(t, p, "~/.vimrc"); c.Action != resource.Update || c.Conflict || c.Detail != "replace managed file with symlink -> "+src {
		t.Fatalf("copy -> symlink: %s conflict=%v %q", c.Action, c.Conflict, c.Detail)
	}
	if got, _ := os.Readlink(h.home_(".vimrc")); got != src {
		t.Fatalf("link: %q", got)
	}
	if _, err := os.Lstat(h.home_(".vimrc.msw-orig")); !errors.Is(err, fs.ErrNotExist) || h.state("~/.vimrc").String("backup") != "" {
		t.Fatal("the managed copy was kept as a backup")
	}
	h.idempotent()

	h.spec(copySpec)
	p = h.apply()
	if c := change(t, p, "~/.vimrc"); c.Action != resource.Update || c.Conflict {
		t.Fatalf("symlink -> copy: %s conflict=%v", c.Action, c.Conflict)
	}
	if fi, err := os.Lstat(h.home_(".vimrc")); err != nil || !fi.Mode().IsRegular() || read(t, h.home_(".vimrc")) != "set nu\n" {
		t.Fatalf("not a regular copy: %v", err)
	}
	h.idempotent()

	if err := os.WriteFile(h.home_(".vimrc"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.spec(linkSpec)
	_, p = h.plan()
	if c := change(t, p, "~/.vimrc"); !c.Conflict || c.Blocked == "" {
		t.Fatalf("edited copy -> symlink: conflict=%v %q", c.Conflict, c.Blocked)
	}
}

func assertNoLeak(t *testing.T, p *engine.Plan, secrets ...string) {
	t.Helper()
	for _, c := range p.Changes {
		texts := []string{c.Label, c.Detail, c.Reason, c.Blocked, c.Preview, strings.Join(c.Notes, " "), fmt.Sprint(c.Diff), fmt.Sprint(c.NewState)}
		if c.Live != nil {
			texts = append(texts, fmt.Sprint(c.Live.Attrs))
		}
		if c.Desired != nil {
			texts = append(texts, fmt.Sprint(c.Desired.Attrs))
		}
		for _, s := range secrets {
			for _, x := range texts {
				if strings.Contains(x, s) {
					t.Fatalf("%s leaks %q in %q", c.Addr, s, x)
				}
			}
		}
	}
}

func TestSensitiveSopsFile(t *testing.T) {
	h := newHarness(t)
	plain := "Host corp\n  Password hunter2\n"
	cipher := encrypt(plain)
	h.write("files/ssh/config.sops", cipher)
	h.spec("files:\n  user:\n    files/ssh/config.sops: \"~/.ssh/config\"\n")
	p := h.apply()
	c := change(t, p, "~/.ssh/config")
	if !c.Sensitive || !strings.Contains(c.Detail, "(sensitive)") {
		t.Fatalf("not sensitive: %v %q", c.Sensitive, c.Detail)
	}
	assertNoLeak(t, p, "hunter2", shaHex(plain))
	if read(t, h.home_(".ssh/config")) != plain || perm(t, h.home_(".ssh/config")) != "0600" {
		t.Fatal("decrypted file not written 0600")
	}
	st := h.state("~/.ssh/config")
	if !st.Bool("sensitive") || st.String("source_sha256") != shaHex(cipher) || !strings.HasPrefix(st.String("hmac"), "hmac-sha256:") || st.String("sha256") != "" {
		t.Fatalf("state: %v", st)
	}
	raw := read(t, h.store.Path)
	if strings.Contains(raw, "hunter2") || strings.Contains(raw, shaHex(plain)) {
		t.Fatalf("state leaks plaintext:\n%s", raw)
	}
	found := false
	for _, s := range h.secrets.added {
		found = found || s == plain
	}
	if !found {
		t.Fatal("plaintext not registered for redaction")
	}
	h.idempotent()

	if err := os.WriteFile(h.home_(".ssh/config"), []byte("Host corp\n  Password hunter3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, p = h.plan()
	c = change(t, p, "~/.ssh/config")
	if c.Action != resource.Update || !c.Drift || !strings.Contains(c.Detail, "content differs (sensitive)") {
		t.Fatalf("drift: %s %v %q", c.Action, c.Drift, c.Detail)
	}
	assertNoLeak(t, p, "hunter2", "hunter3")
	if len(c.Diff) == 0 || !c.Diff[0].Sensitive {
		t.Fatalf("diff: %+v", c.Diff)
	}

	h.write("files/ssh/config.sops", encrypt("Host corp\n  Password hunter4\n"))
	_, p = h.plan()
	if c := change(t, p, "~/.ssh/config"); !c.Conflict || c.Blocked == "" {
		t.Fatalf("sensitive conflict: %v %q", c.Conflict, c.Blocked)
	}
}

func TestSensitiveWithoutHMACKey(t *testing.T) {
	h := newHarness(t)
	h.secrets.hmacKey = nil
	h.write("files/netrc.sops", encrypt("machine x password p1\n"))
	h.spec("files:\n  user:\n    files/netrc.sops: \"~/.netrc\"\n")
	h.apply()
	if st := h.state("~/.netrc"); st.String("hmac") != "" || st.String("source_sha256") == "" {
		t.Fatalf("state: %v", st)
	}
	h.idempotent()
	if err := os.WriteFile(h.home_(".netrc"), []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.write("files/netrc.sops", encrypt("machine x password p2\n"))
	p := h.apply()
	if c := change(t, p, "~/.netrc"); c.Conflict || c.Action != resource.Update {
		t.Fatalf("fallback: conflict=%v %s", c.Conflict, c.Action)
	}
	if read(t, h.home_(".netrc")) != "machine x password p2\n" {
		t.Fatal("not converged")
	}
}

func TestSensitiveMissingKey(t *testing.T) {
	h := newHarness(t)
	h.secrets.key = false
	h.write("files/netrc.sops", encrypt("machine x password p1\n"))
	h.spec("files:\n  user:\n    files/netrc.sops: \"~/.netrc\"\n")
	if _, err := h.engine().Plan(context.Background()); err == nil || !strings.Contains(err.Error(), "--skip-sensitive") {
		t.Fatalf("plan error: %v", err)
	}
	h.mopts.SkipSensitive = true
	_, p := h.plan()
	c := change(t, p, "~/.netrc")
	if c.Action != resource.Noop || c.Reason != "unknown (cannot decrypt), skipped" || !c.Sensitive {
		t.Fatalf("skip: %s %q", c.Action, c.Reason)
	}
	h.apply()
	if _, err := os.Lstat(h.home_(".netrc")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("skipped file was written")
	}
}

func TestTemplateSecretIsSensitive(t *testing.T) {
	h := newHarness(t)
	h.write("files/netrc.tmpl", "machine corp login {{ .Vars.login }} password {{ secret \"token\" }}\n")
	h.spec("vars:\n  login: \"max\"\nsecrets:\n  token: \"s3cr3t-token\"\nfiles:\n  user:\n    files/netrc.tmpl:\n      dest: \"~/.netrc\"\n      method: \"template\"\n")
	p := h.apply()
	c := change(t, p, "~/.netrc")
	if !c.Sensitive {
		t.Fatal("template using secret is not sensitive")
	}
	assertNoLeak(t, p, "s3cr3t-token")
	if read(t, h.home_(".netrc")) != "machine corp login max password s3cr3t-token\n" || perm(t, h.home_(".netrc")) != "0600" {
		t.Fatal("template not rendered 0600")
	}
	st := h.state("~/.netrc")
	if !st.Bool("sensitive") || st.String("source_sha256") != shaHex(read(t, filepath.Join(h.repo, "files/netrc.tmpl"))) {
		t.Fatalf("state: %v", st)
	}
	if strings.Contains(read(t, h.store.Path), "s3cr3t-token") {
		t.Fatal("state leaks the secret")
	}
	h.idempotent()
}

func TestOnChangeUserScope(t *testing.T) {
	h := newHarness(t)
	h.write("files/a", "a\n")
	h.write("files/b", "b\n")
	h.spec("files:\n  user:\n    files/a:\n      dest: \"~/a\"\n      on_change: \"reload\"\n    files/b:\n      dest: \"~/b\"\n      on_change: \"reload\"\n")
	h.apply()
	if got := strings.Join(h.fake.Mutations(), "\n"); got != "sh -c reload" {
		t.Fatalf("handlers: %q", got)
	}
	h.fake.Reset()
	h.apply()
	if got := h.fake.Mutations(); len(got) != 0 {
		t.Fatalf("handler ran without a change: %v", got)
	}
}

func TestDryRun(t *testing.T) {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "v1\n")
	h.write("files/keyd/default.conf", "k\n")
	dest := filepath.Join(h.sys, "etc/keyd/default.conf")
	h.spec(fmt.Sprintf("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n  system:\n    files/keyd/default.conf: %q\n", dest))
	h.mopts.DryRun = true
	h.apply()
	if _, err := os.Lstat(h.home_(".zshrc")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("dry run wrote a user file")
	}
	if got := h.fake.Mutations(); len(got) != 0 {
		t.Fatalf("dry run ran: %v", got)
	}
}

func TestPlanDiffPreview(t *testing.T) {
	h := newHarness(t)
	h.write("files/zsh/zshrc", "a\nb\n")
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n")
	h.mopts.Diff = true
	_, p := h.plan()
	if pv := change(t, p, "~/.zshrc").Preview; !strings.Contains(pv, "--- /dev/null") || !strings.Contains(pv, "+a\n+b") {
		t.Fatalf("create preview: %q", pv)
	}
	h.apply()
	if err := os.WriteFile(h.home_(".zshrc"), []byte("a\nlocal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, p = h.plan()
	if pv := change(t, p, "~/.zshrc").Preview; !strings.Contains(pv, "-local\n+b") || strings.HasSuffix(pv, "\n") {
		t.Fatalf("update preview: %q", pv)
	}
	h.mopts.Diff = false
	if _, p = h.plan(); change(t, p, "~/.zshrc").Preview != "" {
		t.Fatal("preview without --diff")
	}
}

func TestMaskedTemplateDiff(t *testing.T) {
	h := newHarness(t)
	h.write("files/git/gitconfig.tmpl", "[user]\n\tname = {{ secret \"name\" }}\n\temail = {{ secret \"email\" }}\n\tlogin = {{ .Vars.login }}\n[core]\n\teditor = vim\n")
	h.spec("vars:\n  login: \"${secret.tok}\"\nsecrets:\n  name: \"Real Name\"\n  email: \"new@corp.test\"\n  tok: \"tok-value-123\"\n" +
		"files:\n  user:\n    files/git/gitconfig.tmpl:\n      dest: \"~/.gitconfig\"\n      method: \"template\"\n")
	live := "[user]\n    name = \"Real Name\"\n    email = old@corp.test\n    login = tok-value-123\n[core]\n    editor = nano\n"
	if err := os.WriteFile(h.home_(".gitconfig"), []byte(live), 0o644); err != nil {
		t.Fatal(err)
	}
	h.mopts.Diff = true
	e, p := h.plan()
	c := change(t, p, "~/.gitconfig")
	assertNoLeak(t, p, "Real Name", "new@corp.test", "old@corp.test", "tok-value-123")
	for _, want := range []string{
		"+++ files/git/gitconfig.tmpl (sensitive values masked)",
		"-    name = \"(sensitive:name)\"",
		"-    email = (sensitive:email, changed)",
		"-    login = (sensitive:vars.login)",
		"-    editor = nano",
		"+\tname = (sensitive:name)",
		"+\temail = (sensitive:email)",
		"+\tlogin = (sensitive:vars.login)",
		"+\teditor = vim",
	} {
		if !strings.Contains(c.Preview, want) {
			t.Fatalf("preview lacks %q:\n%s", want, c.Preview)
		}
	}
	d, err := files.Diff(context.Background(), e.RT, "~/.gitconfig")
	if err != nil || d != c.Preview+"\n" {
		t.Fatalf("files diff: %q %v", d, err)
	}

	same := strings.NewReplacer("old@corp.test", "new@corp.test", "nano", "vim", "    ", "\t", "\"Real Name\"", "Real Name").Replace(live)
	if err := os.WriteFile(h.home_(".gitconfig"), []byte(same+"extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, p = h.plan()
	if pv := change(t, p, "~/.gitconfig").Preview; !strings.Contains(pv, "-extra") || strings.Contains(pv, "changed") || strings.Contains(pv, "new@corp.test") {
		t.Fatalf("unchanged secrets preview: %q", pv)
	}

	h.mopts.ShowSensitive = true
	_, p = h.plan()
	if pv := change(t, p, "~/.gitconfig").Preview; !strings.Contains(pv, " \tlogin = tok-value-123") {
		t.Fatalf("--show-sensitive preview: %q", pv)
	}
}

func TestDiffAndPull(t *testing.T) {
	h := newHarness(t)
	src := h.write("files/zsh/zshrc", "a\nb\n")
	h.write("files/git/gitconfig.tmpl", "x\n")
	h.write("files/ssh/config.sops", encrypt("secret line\n"))
	h.spec("files:\n  user:\n    files/zsh/zshrc: \"~/.zshrc\"\n    files/git/gitconfig.tmpl:\n      dest: \"~/.gitconfig\"\n      method: \"template\"\n    files/ssh/config.sops: \"~/.ssh/config\"\n")
	h.apply()
	ctx := context.Background()
	rt := h.engine().RT
	if d, err := files.Diff(ctx, rt, "~/.zshrc"); err != nil || d != "" {
		t.Fatalf("in sync diff: %q %v", d, err)
	}
	if err := os.WriteFile(h.home_(".zshrc"), []byte("a\nlocal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := files.Diff(ctx, rt, h.home_(".zshrc"))
	if err != nil || !strings.Contains(d, "-local\n") || !strings.Contains(d, "+b\n") {
		t.Fatalf("diff: %q %v", d, err)
	}

	if err := os.WriteFile(h.home_(".ssh/config"), []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d, err := files.Diff(ctx, rt, "files:~/.ssh/config"); err != nil || d != "content differs (sensitive)" {
		t.Fatalf("sensitive diff: %q %v", d, err)
	}
	rt.Opts.ShowSensitive = true
	if d, err := files.Diff(ctx, rt, "~/.ssh/config"); err != nil || !strings.Contains(d, "+secret line") {
		t.Fatalf("shown sensitive diff: %q %v", d, err)
	}

	got, err := files.Pull(ctx, rt, "~/.zshrc")
	if err != nil || got != src || read(t, src) != "a\nlocal\n" {
		t.Fatalf("pull: %q %v", got, err)
	}
	if _, err := files.Pull(ctx, rt, "~/.gitconfig"); err == nil {
		t.Fatal("pulled a template")
	}
	if _, err := files.Pull(ctx, rt, "~/.ssh/config"); err == nil {
		t.Fatal("pulled a SOPS source")
	}
	if _, err := files.Diff(ctx, rt, "~/.nope"); err == nil {
		t.Fatal("diff of an unmanaged file")
	}
}
