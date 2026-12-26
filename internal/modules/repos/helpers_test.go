package repos

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"msw/internal/facts"
	"msw/internal/keys"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/testsys"
)

var (
	debian  = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", SystemPM: "apt"}
	fedora5 = facts.Facts{OS: "linux", Distro: "fedora", Version: "42", Arch: "x86_64", SystemPM: "dnf5"}
	fedora4 = facts.Facts{OS: "linux", Distro: "fedora", Version: "40", Arch: "x86_64", SystemPM: "dnf"}
)

type fakeSecrets struct{ sensitive []string }

func (s *fakeSecrets) IsSops(string, []byte) bool                     { return false }
func (s *fakeSecrets) DecryptFile(_ string, d []byte) ([]byte, error) { return d, nil }
func (s *fakeSecrets) AddSensitive(v string)                          { s.sensitive = append(s.sensitive, v) }
func (s *fakeSecrets) HMAC(d []byte) (string, bool) {
	mac := hmac.New(sha256.New, []byte("test-key"))
	mac.Write(d)
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil)), true
}

func newKey(t *testing.T) ([]byte, string) {
	t.Helper()
	e, err := openpgp.NewEntity("Repo Signing", "", "repo@example.com", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	armored, err := keys.Armor(openpgp.EntityList{e})
	if err != nil {
		t.Fatal(err)
	}
	return armored, keys.Fingerprints(openpgp.EntityList{e})[0]
}

func keyServer(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// harness runs desired, observe, plan and apply like the engine, with state in memory.
type harness struct {
	t     *testing.T
	root  string
	fx    facts.Facts
	spec  *spec.Spec
	fake  *runner.Fake
	sys   *testsys.Repos
	sec   *fakeSecrets
	state map[resource.Address]resource.Attrs
	m     *Mod
	rt    *modules.Runtime
	// unreadable makes one file fail to read with a permission error, like a root-owned 0600 file.
	unreadable string
}

func newHarness(t *testing.T, fx facts.Facts) *harness {
	root := t.TempDir()
	h := &harness{t: t, root: root, fx: fx, spec: &spec.Spec{}, fake: &runner.Fake{}, sys: testsys.NewRepos(root), sec: &fakeSecrets{}, state: map[resource.Address]resource.Attrs{}}
	h.sys.Wire(h.fake)
	return h
}

func (h *harness) newRun() {
	h.m = &Mod{Root: h.root, Fetcher: &keys.Fetcher{AllowHTTP: true}, readFile: func(p string) ([]byte, error) {
		if p == h.unreadable {
			return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrPermission}
		}
		return os.ReadFile(p)
	}}
	h.rt = &modules.Runtime{Facts: h.fx, Spec: h.spec, Run: h.fake}
	if h.sec != nil {
		h.rt.Secrets = h.sec
	}
	h.fake.Reset()
}

func (h *harness) tryPlan() ([]*resource.Change, *modules.DesiredSet, error) {
	h.newRun()
	ctx := context.Background()
	ds, err := h.m.Desired(h.rt)
	if err != nil {
		return nil, nil, err
	}
	desired := map[resource.Address]*resource.Desired{}
	for _, d := range ds.Resources {
		desired[d.Addr] = d
	}
	inv := &modules.Inventory{Desired: desired, State: h.state}
	var addrs []resource.Address
	for _, mod := range h.m.Owns() {
		addrs = append(addrs, inv.InModule(mod)...)
	}
	obs, err := h.m.Observe(ctx, h.rt, &modules.Query{Addrs: addrs})
	if err != nil {
		return nil, nil, err
	}
	var cs []*resource.Change
	for _, a := range addrs {
		st, inState := h.state[a]
		c, err := h.m.Plan(ctx, h.rt, &modules.PlanItem{Addr: a, Desired: desired[a], State: st, InState: inState, Live: obs.Live[a]})
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", a, err)
		}
		cs = append(cs, c)
	}
	return cs, ds, nil
}

func (h *harness) plan() []*resource.Change {
	h.t.Helper()
	cs, _, err := h.tryPlan()
	if err != nil {
		h.t.Fatal(err)
	}
	return cs
}

func (h *harness) applyResults() ([]*resource.Change, []resource.Result) {
	h.t.Helper()
	var pending []*resource.Change
	for _, c := range h.plan() {
		if c.Action != resource.Noop {
			pending = append(pending, c)
		}
	}
	results := h.m.Apply(context.Background(), h.rt, pending)
	for i, r := range results {
		a := pending[i].Action
		switch {
		case r.Forget || r.Err == nil && (a.IsRemoval() || a == resource.Forget):
			delete(h.state, r.Addr)
		case r.State != nil:
			h.state[r.Addr] = r.State
		}
	}
	return pending, results
}

func (h *harness) apply() []*resource.Change {
	h.t.Helper()
	cs, results := h.applyResults()
	for _, r := range results {
		if r.Err != nil {
			h.t.Fatalf("%s: %v", r.Addr, r.Err)
		}
	}
	return cs
}

func (h *harness) noChanges() {
	h.t.Helper()
	for _, c := range h.plan() {
		if c.Action != resource.Noop {
			h.t.Fatalf("idempotence: %s", summary([]*resource.Change{c}))
		}
	}
	if m := h.fake.Mutations(); len(m) > 0 {
		h.t.Fatalf("plan mutated: %v", m)
	}
}

func (h *harness) read(p string) string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.root, p))
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

func (h *harness) exists(p string) bool {
	_, err := os.Stat(filepath.Join(h.root, p))
	return err == nil
}

func (h *harness) mode(p string) os.FileMode {
	h.t.Helper()
	st, err := os.Stat(filepath.Join(h.root, p))
	if err != nil {
		h.t.Fatal(err)
	}
	return st.Mode().Perm()
}

func pending(cs []*resource.Change) []*resource.Change {
	var out []*resource.Change
	for _, c := range cs {
		if c.Action != resource.Noop {
			out = append(out, c)
		}
	}
	return out
}

func summary(cs []*resource.Change) string {
	var parts []string
	for _, c := range pending(cs) {
		parts = append(parts, fmt.Sprintf("%s %s [%s: %s]", c.Action, c.Addr, c.Label, c.Detail))
	}
	return strings.Join(parts, "; ")
}

// installRe matches the install argv for dest, whatever the temp source path is.
func installRe(mode, root, dest string) *regexp.Regexp {
	return regexp.MustCompile(`^sudo install -D -m ` + mode + ` -o root -g root \S+/msw-repos-[^/]+/` + regexp.QuoteMeta(filepath.Base(dest)) + ` ` + regexp.QuoteMeta(filepath.Join(root, dest)) + `$`)
}

func matchCmds(t *testing.T, got []string, want ...any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("commands:\n  %s\nwant %d", strings.Join(got, "\n  "), len(want))
	}
	for i, w := range want {
		switch w := w.(type) {
		case string:
			if got[i] != w {
				t.Fatalf("command %d: %q, want %q", i, got[i], w)
			}
		case *regexp.Regexp:
			if !w.MatchString(got[i]) {
				t.Fatalf("command %d: %q, want match %s", i, got[i], w)
			}
		}
	}
}
