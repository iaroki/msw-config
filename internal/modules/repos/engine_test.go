package repos

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/modules"
	"msw/internal/modules/pkgsystem"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/testsys"
)

type engineHarness struct {
	t     *testing.T
	dir   string
	root  string
	apt   *testsys.Apt
	sys   *testsys.Repos
	fake  *runner.Fake
	store *state.Store
	http  *http.Client
}

func (h *engineHarness) spec(body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "debian.yaml"), []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *engineHarness) plan() (*engine.Engine, *engine.Plan) {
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
	rt := &modules.Runtime{Facts: debian, Spec: s, Config: &cfg.Config, Run: h.fake, State: st, HTTP: h.http, Opts: modules.Options{AllowCollateral: true}}
	e := &engine.Engine{RT: rt, Modules: []modules.Module{pkgsystem.New(), &Mod{Root: h.root}}, State: st}
	p, err := e.Plan(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return e, p
}

func (h *engineHarness) apply() *engine.Plan {
	h.t.Helper()
	e, p := h.plan()
	h.fake.Reset()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := rep.Err(); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func enginePlan(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		parts = append(parts, string(c.Action)+" "+c.Addr.String())
	}
	return strings.Join(parts, "; ")
}

func indexOf(cmds []string, prefix string) int {
	return slices.IndexFunc(cmds, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func TestHashiCorpRepoAndPinnedPackage(t *testing.T) {
	key, fp := newKey(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gpg" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(key)
	}))
	defer srv.Close()
	dir := t.TempDir()
	h := &engineHarness{t: t, dir: dir, root: t.TempDir(), apt: testsys.NewApt(), fake: &runner.Fake{}, store: &state.Store{Path: filepath.Join(dir, "debian.state.yaml")}, http: srv.Client()}
	h.sys = testsys.NewRepos(h.root)
	h.apt.Wire(h.fake)
	h.sys.Wire(h.fake)
	h.apt.Available["terraform"] = []string{"1.10.0-1", "1.9.8-1", "1.9.7-1"}

	h.spec(fmt.Sprintf(`repos:
  apt:
    hashicorp:
      uris: "https://apt.releases.hashicorp.com"
      suites: "trixie"
      components: "main"
      architectures: "amd64"
      key_url: "%s/gpg"
      key_fingerprint: "%s"
packages:
  system:
    install:
      - name: "terraform"
        version: "1.9.*"
        repo: "hashicorp"
`, srv.URL, fp))
	p := h.apply()
	if got := enginePlan(p); got != "create repos.apt:hashicorp; create packages.system:terraform" {
		t.Fatalf("plan: %s", got)
	}
	muts := h.fake.Mutations()
	src := indexOf(muts, "sudo install -D -m 0644 -o root -g root ")
	srcFile := slices.IndexFunc(muts, func(c string) bool { return strings.HasSuffix(c, hcSources) })
	update := indexOf(muts, "sudo apt-get update")
	install := indexOf(muts, "sudo apt-get install")
	if src < 0 || srcFile < 0 || update < srcFile || install < update {
		t.Fatalf("order (repo files, forced apt-get update, install):\n  %s", strings.Join(muts, "\n  "))
	}
	if !strings.HasSuffix(muts[install], " terraform=1.9.8-1") {
		t.Fatalf("install: %s", muts[install])
	}
	if !h.apt.Has("terraform") || !strings.Contains(readFile(t, h.root, hcSources), "Signed-By: "+hcKeyring) {
		t.Fatal("repo or package missing")
	}
	st, _ := h.store.Load("debian.yaml")
	if a, _ := st.Get(resource.Addr(Apt, "hashicorp")); a.String("key_fingerprint") != fp {
		t.Fatalf("repo state: %v", a)
	}
	if a, _ := st.Get(resource.Addr("packages.system", "terraform")); a.String("repo") != "hashicorp" {
		t.Fatalf("package state: %v", a)
	}

	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", enginePlan(p))
	}

	h.spec("packages:\n  system:\n    install: []\n")
	p = h.apply()
	if got := enginePlan(p); got != "delete repos.apt:hashicorp; delete packages.system:terraform" {
		t.Fatalf("remove plan: %s", got)
	}
	muts = h.fake.Mutations()
	remove := indexOf(muts, "sudo apt-get remove")
	rm := indexOf(muts, "sudo rm -f ")
	if remove < 0 || rm < remove {
		t.Fatalf("order (uninstall before repo delete):\n  %s", strings.Join(muts, "\n  "))
	}
	if h.apt.Has("terraform") {
		t.Fatal("terraform still installed")
	}
	for _, f := range []string{hcSources, hcKeyring} {
		if _, err := os.Stat(filepath.Join(h.root, f)); !os.IsNotExist(err) {
			t.Fatalf("%s left behind", f)
		}
	}
	st, _ = h.store.Load("debian.yaml")
	if len(st.Addresses()) != 0 {
		t.Fatalf("state: %v", st.Addresses())
	}
}

func readFile(t *testing.T, root, p string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, p))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
