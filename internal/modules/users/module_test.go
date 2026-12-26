package users_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/modules"
	"msw/internal/modules/pkgsystem"
	"msw/internal/modules/users"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/testsys"
)

var debian = facts.Facts{OS: "linux", Distro: "debian", Arch: "amd64", Hostname: "debian", User: "tester", SystemPM: "apt", Systemd: true}

type harness struct {
	t     *testing.T
	dir   string
	apt   *testsys.Apt
	lin   *testsys.Linux
	fake  *runner.Fake
	store *state.Store
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	lin, err := testsys.NewLinux(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, dir: t.TempDir(), apt: testsys.NewApt(), lin: lin, fake: &runner.Fake{}}
	h.apt.Wire(h.fake)
	lin.Wire(h.fake)
	lin.Installed = h.apt.Has
	h.store = &state.Store{Path: filepath.Join(h.dir, "debian.state.yaml")}
	return h
}

func (h *harness) spec(body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "debian.yaml"), []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) engine() *engine.Engine {
	h.t.Helper()
	s, err := spec.Load(context.Background(), filepath.Join(h.dir, "debian.yaml"), spec.Options{Facts: debian})
	if err != nil {
		h.t.Fatal(err)
	}
	cfg, err := config.Resolve(nil, func(string) string { return "" }, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	st, err := h.store.Load("debian.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	m := users.New()
	m.Root = h.lin.Root
	rt := &modules.Runtime{Facts: debian, Spec: s, Config: &cfg.Config, Run: h.lin.Runner(h.fake), State: st}
	return &engine.Engine{RT: rt, Modules: []modules.Module{pkgsystem.New(), m}, State: st}
}

func (h *harness) plan() (*engine.Engine, *engine.Plan, error) {
	h.t.Helper()
	e := h.engine()
	p, err := e.Plan(context.Background())
	return e, p, err
}

func (h *harness) apply() (*engine.Plan, *engine.Report) {
	h.t.Helper()
	e, p, err := h.plan()
	if err != nil {
		h.t.Fatal(err)
	}
	h.fake.Reset()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return p, rep
}

func (h *harness) state(id string) (resource.Attrs, bool) {
	h.t.Helper()
	st, err := h.store.Load("debian.yaml")
	if err != nil {
		h.t.Fatal(err)
	}
	return st.Get(resource.Addr(users.Module, id))
}

func summary(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		parts = append(parts, string(c.Action)+" "+c.Addr.String())
	}
	return strings.Join(parts, "; ")
}

func TestGroupsBatchedAndAdopted(t *testing.T) {
	h := newHarness(t)
	h.spec("users:\n  - name: \"tester\"\n    groups:\n      - \"sudo\"\n      - \"kvm\"\n      - \"audio\"\n")
	p, rep := h.apply()
	if err := rep.Err(); err != nil {
		t.Fatal(err)
	}
	if got := summary(p); got != "create users:tester/group/audio; create users:tester/group/kvm; adopt users:tester/group/sudo" {
		t.Fatalf("plan: %s", got)
	}
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo usermod -aG audio,kvm tester"}) {
		t.Fatalf("mutations: %v", muts)
	}
	if len(rep.Notices) != 1 || !strings.HasPrefix(rep.Notices[0], "group membership changed for tester") {
		t.Fatalf("notices: %v", rep.Notices)
	}
	if a, _ := h.state("tester/group/sudo"); a.String("origin") != "adopted" {
		t.Fatalf("sudo state: %v", a)
	}
	if a, _ := h.state("tester/group/kvm"); a.String("origin") != "created" {
		t.Fatalf("kvm state: %v", a)
	}
	if _, p, err := h.plan(); err != nil || p.HasChanges() {
		t.Fatalf("re-plan: %v %s", err, summary(p))
	}
	h.lin.Users["tester"].Groups = []string{"sudo", "audio"}
	_, p, err := h.plan()
	if err != nil {
		t.Fatal(err)
	}
	if c := p.ByAddr[resource.Addr(users.Module, "tester/group/kvm")]; c == nil || c.Action != resource.Recreate || !c.Drift {
		t.Fatalf("drift: %s", summary(p))
	}
}

func TestRemoveGroups(t *testing.T) {
	h := newHarness(t)
	h.spec("users:\n  - name: \"tester\"\n    remove_groups:\n      - \"sudo\"\n      - \"video\"\n")
	p, rep := h.apply()
	if err := rep.Err(); err != nil {
		t.Fatal(err)
	}
	if got := summary(p); got != "remove users:tester/remove_group/sudo" {
		t.Fatalf("plan: %s", got)
	}
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo gpasswd -d tester sudo"}) {
		t.Fatalf("mutations: %v", muts)
	}
	if h.lin.MemberOf("tester", "sudo") {
		t.Fatal("still in sudo")
	}
	if _, ok := h.state("tester/remove_group/sudo"); ok {
		t.Fatal("remove_groups entry in state")
	}
	if _, p, err := h.plan(); err != nil || p.HasChanges() {
		t.Fatalf("re-plan: %v %s", err, summary(p))
	}
}

func TestPlanErrors(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.lin.Root, "usr/bin/fish"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ body, want string }{
		{"users:\n  - name: \"nobody\"\n    groups:\n      - \"sudo\"\n", `user "nobody" does not exist`},
		{"users:\n  - name: \"tester\"\n    groups:\n      - \"sudo\"\n    remove_groups:\n      - \"sudo\"\n", "group sudo is in both groups and remove_groups"},
		{"users:\n  - name: \"tester\"\n    shell: \"/usr/bin/fish\"\n", "shell /usr/bin/fish is not listed in /etc/shells"},
		{"users:\n  - name: \"tester\"\n    shell: \"/usr/bin/nu\"\n", "shell /usr/bin/nu does not exist and nothing in the spec provides it.\n    Add \"nu\" to packages.system."},
		{"users:\n  - name: \"tester\"\n    groups:\n      - \"podman\"\n", `Add requires: "packages.system:<package>" with the package that creates it.`},
	} {
		h.spec(tc.body)
		if _, _, err := h.plan(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.body, err)
		}
	}
}

func TestInstalledProviderWithoutGroup(t *testing.T) {
	h := newHarness(t)
	h.apt.Installed["foo"] = &testsys.AptPkg{Version: "1"}
	h.spec("packages:\n  system:\n    install:\n      - \"foo\"\nusers:\n  - name: \"tester\"\n    groups:\n      - \"foo\"\n")
	if _, _, err := h.plan(); err == nil || !strings.Contains(err.Error(), `group "foo" does not exist, and packages.system:foo did not create it`) {
		t.Fatalf("plan: %v", err)
	}
}

func TestDeferredGroupStillMissing(t *testing.T) {
	h := newHarness(t)
	h.spec("packages:\n  system:\n    install:\n      - \"foo\"\nusers:\n  - name: \"tester\"\n    groups:\n      - \"foo\"\n      - \"kvm\"\n")
	_, rep := h.apply()
	if rep.Failed != 1 || !strings.Contains(rep.Err().Error(), `users:tester/group/foo: group "foo" still does not exist after its dependencies applied`) {
		t.Fatalf("report: %v", rep.Err())
	}
	if !h.apt.Has("foo") || !h.lin.MemberOf("tester", "kvm") {
		t.Fatal("independent changes did not run")
	}
}

func TestShellRestoreSkippedWhenChangedOutside(t *testing.T) {
	h := newHarness(t)
	h.lin.Provides["zsh"] = testsys.Provides{Shells: []string{"/usr/bin/zsh"}}
	h.spec("packages:\n  system:\n    install:\n      - \"zsh\"\nusers:\n  - name: \"tester\"\n    shell: \"/usr/bin/zsh\"\n")
	if _, rep := h.apply(); rep.Err() != nil {
		t.Fatal(rep.Err())
	}
	h.lin.Users["tester"].Shell = "/usr/bin/bash"
	h.spec("packages:\n  system:\n    install:\n      - \"zsh\"\nusers:\n  - name: \"tester\"\n")
	p, rep := h.apply()
	if rep.Err() != nil {
		t.Fatal(rep.Err())
	}
	c := p.ByAddr[resource.Addr(users.Module, "tester/shell")]
	if c.Action != resource.Forget || c.Detail != "removed from spec; shell changed outside msw, kept" {
		t.Fatalf("plan: %+v", c)
	}
	if h.lin.Shell("tester") != "/usr/bin/bash" {
		t.Fatal("shell changed")
	}
}

func TestShellSetAndRestore(t *testing.T) {
	h := newHarness(t)
	h.spec("users:\n  - name: \"tester\"\n    shell: \"/usr/bin/bash\"\n")
	p, rep := h.apply()
	if err := rep.Err(); err != nil {
		t.Fatal(err)
	}
	if c := p.ByAddr[resource.Addr(users.Module, "tester/shell")]; c.Action != resource.Update || c.Label != "set" || c.Detail != "/bin/bash -> /usr/bin/bash" {
		t.Fatalf("plan: %+v", c)
	}
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo usermod -s /usr/bin/bash tester"}) {
		t.Fatalf("mutations: %v", muts)
	}
	if a, _ := h.state("tester/shell"); a.String("value") != "/usr/bin/bash" || a.String("previous") != "/bin/bash" {
		t.Fatalf("state: %v", a)
	}
	if _, p, err := h.plan(); err != nil || p.HasChanges() {
		t.Fatalf("re-plan: %v %s", err, summary(p))
	}

	h.lin.Users["tester"].Shell = "/bin/sh"
	_, p, err := h.plan()
	if err != nil {
		t.Fatal(err)
	}
	if c := p.ByAddr[resource.Addr(users.Module, "tester/shell")]; c.Action != resource.Update || !c.Drift {
		t.Fatalf("drift: %+v", c)
	}
	h.lin.Users["tester"].Shell = "/usr/bin/bash"

	h.spec("users:\n  - name: \"tester\"\n")
	p, rep = h.apply()
	if err := rep.Err(); err != nil {
		t.Fatal(err)
	}
	if c := p.ByAddr[resource.Addr(users.Module, "tester/shell")]; c.Action != resource.Delete || c.Label != "restore" {
		t.Fatalf("removal: %+v", c)
	}
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo usermod -s /bin/bash tester"}) {
		t.Fatalf("restore: %v", muts)
	}
	if _, ok := h.state("tester/shell"); ok {
		t.Fatal("shell still in state")
	}
	if len(rep.Notices) != 0 {
		t.Fatalf("notices for a shell change: %v", rep.Notices)
	}
}

func TestShellAdoptedAndForgotten(t *testing.T) {
	h := newHarness(t)
	h.spec("users:\n  - name: \"tester\"\n    shell: \"/bin/bash\"\n")
	p, _ := h.apply()
	if got := summary(p); got != "adopt users:tester/shell" || len(h.fake.Mutations()) != 0 {
		t.Fatalf("plan: %s, ran %v", got, h.fake.Mutations())
	}
	h.spec("users:\n  - name: \"tester\"\n")
	p, _ = h.apply()
	if c := p.ByAddr[resource.Addr(users.Module, "tester/shell")]; c.Action != resource.Forget || c.Detail != "removed from spec; shell kept" {
		t.Fatalf("removal: %+v", c)
	}
	if len(h.fake.Mutations()) != 0 {
		t.Fatalf("forget ran %v", h.fake.Mutations())
	}
}

func TestShellRestoreSkippedWhenPreviousGone(t *testing.T) {
	h := newHarness(t)
	h.spec("users:\n  - name: \"tester\"\n    shell: \"/usr/bin/bash\"\n")
	if _, rep := h.apply(); rep.Err() != nil {
		t.Fatal(rep.Err())
	}
	if err := os.WriteFile(filepath.Join(h.lin.Root, "etc/shells"), []byte("/bin/sh\n/usr/bin/bash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.spec("users:\n  - name: \"tester\"\n")
	p, _ := h.apply()
	if c := p.ByAddr[resource.Addr(users.Module, "tester/shell")]; c.Action != resource.Forget || c.Detail != "removed from spec; previous shell /bin/bash is gone, kept /usr/bin/bash" {
		t.Fatalf("removal: %+v", c)
	}
	if h.lin.Shell("tester") != "/usr/bin/bash" || len(h.fake.Mutations()) != 0 {
		t.Fatalf("shell %s, ran %v", h.lin.Shell("tester"), h.fake.Mutations())
	}
}

func TestDroppedGroupIsForgottenAndKept(t *testing.T) {
	h := newHarness(t)
	h.spec("users:\n  - name: \"tester\"\n    groups:\n      - \"kvm\"\n")
	if _, rep := h.apply(); rep.Err() != nil {
		t.Fatal(rep.Err())
	}
	h.spec("users:\n  - name: \"tester\"\n")
	p, _ := h.apply()
	if c := p.ByAddr[resource.Addr(users.Module, "tester/group/kvm")]; c.Action != resource.Forget || c.Detail != "removed from spec; membership in kvm kept" {
		t.Fatalf("removal: %+v", c)
	}
	if !h.lin.MemberOf("tester", "kvm") || len(h.fake.Mutations()) != 0 {
		t.Fatalf("membership changed: ran %v", h.fake.Mutations())
	}
	if _, ok := h.state("tester/group/kvm"); ok {
		t.Fatal("group still in state")
	}
}
