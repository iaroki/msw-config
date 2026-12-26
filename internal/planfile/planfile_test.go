package planfile

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"msw/internal/engine"
	"msw/internal/resource"
	"msw/internal/spec"
	"msw/internal/state"
)

func planOf(changes ...string) *engine.Plan {
	p := &engine.Plan{ByAddr: map[resource.Address]*resource.Change{}}
	for _, c := range changes {
		act, a, _ := strings.Cut(c, " ")
		addr, err := resource.ParseAddress(a)
		if err != nil {
			panic(err)
		}
		ch := &resource.Change{Addr: addr, Action: resource.Action(act), Label: act}
		p.Changes = append(p.Changes, ch)
		p.ByAddr[addr] = ch
	}
	return p
}

// savedState returns a state that exists on disk with the given serial.
func savedState(t *testing.T, serial int) *state.State {
	t.Helper()
	s := &state.Store{Path: filepath.Join(t.TempDir(), "x.state.yaml")}
	st := state.New("x.yaml")
	for i := range serial {
		st.Set(resource.Addr("pkg", string(rune('a'+i))), resource.Attrs{})
		if err := s.Save(st, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func TestRoundTrip(t *testing.T) {
	st := savedState(t, 2)
	src := &spec.RemoteInfo{URL: "https://github.com/o/r/blob/main/x.yaml", Ref: "main", Commit: "a1b2c3"}
	p := planOf("noop pkg:keep", "create pkg:new", "delete pkg:old")
	f := FromPlan(p, st, File{Spec: "x.yaml", SpecHash: "sha256:1", Source: src, State: "/repo/x.state.yaml", Targets: []string{"pkg"}, Skips: []string{"svc"},
		Vars: VarNames([]string{"token=s3cret", "env=work"}), NoDeps: true, SkipSensitive: true})
	data := f.Marshal()
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if bin, err := exec.LookPath("yamllint"); err == nil {
		cfg, _ := filepath.Abs("../../.yamllint")
		if out, err := exec.Command(bin, "-c", cfg, path).CombinedOutput(); err != nil {
			t.Fatalf("yamllint: %s\n%s", out, data)
		}
	}
	if strings.Contains(string(data), "s3cret") {
		t.Fatalf("plan stores a --var value:\n%s", data)
	}
	g, err := Parse(path, data)
	if err != nil {
		t.Fatal(err)
	}
	if g.Lineage != st.Lineage || g.Serial != 2 || g.Source.Commit != "a1b2c3" || len(g.Changes) != 2 || g.Targets[0] != "pkg" || g.Skips[0] != "svc" ||
		g.State != "/repo/x.state.yaml" || !g.NoDeps || !g.SkipSensitive || strings.Join(g.Vars, ",") != "env,token" {
		t.Fatalf("parsed: %+v", g)
	}
	if err := g.Check(p, "sha256:1", src, st); err != nil {
		t.Fatalf("fresh plan is stale: %v", err)
	}
	only := g.Only()
	if len(only) != 2 || !only[resource.Addr("pkg", "new")] || only[resource.Addr("pkg", "keep")] {
		t.Fatalf("only: %v", only)
	}
}

func TestParseRejects(t *testing.T) {
	for body, want := range map[string]string{
		"---\nkind: \"state\"\n":                               "is not a saved plan",
		"---\nkind: \"plan\"\nversion: 2\nchanges: []\n":       "newer msw",
		"---\nkind: \"plan\"\nversion: 1\nchanges: \"oops\"\n": "changes",
	} {
		if _, err := Parse("p.yaml", []byte(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", body, err, want)
		}
	}
}

func TestCheckStaleness(t *testing.T) {
	st := savedState(t, 1)
	src := &spec.RemoteInfo{Commit: "a1"}
	p := planOf("create pkg:new", "delete pkg:old")
	f := FromPlan(p, st, File{Spec: "x.yaml", SpecHash: "h1", Source: src})
	other := savedState(t, 1)
	moved := savedState(t, 1)
	moved.Lineage = st.Lineage
	moved.Serial = 2
	for name, c := range map[string]struct {
		p    *engine.Plan
		hash string
		src  *spec.RemoteInfo
		st   *state.State
		want string
	}{
		"spec":    {p, "h2", src, st, "the spec changed"},
		"commit":  {p, "h1", &spec.RemoteInfo{Commit: "b2"}, st, "the source commit changed"},
		"local":   {p, "h1", nil, st, "the source commit changed"},
		"lineage": {p, "h1", src, other, "another lineage"},
		"serial":  {p, "h1", src, moved, "the state moved (serial 1, now 2)"},
		"added":   {planOf("create pkg:new", "delete pkg:old", "create pkg:more"), "h1", src, st, "the system changed: pkg:more"},
		"gone":    {planOf("create pkg:new"), "h1", src, st, "the system changed: pkg:old"},
		"action":  {planOf("adopt pkg:new", "delete pkg:old"), "h1", src, st, "the system changed: pkg:new"},
	} {
		if err := f.Check(c.p, c.hash, c.src, c.st); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestCheckWithoutStateFile(t *testing.T) {
	fresh := state.New("x.yaml")
	p := planOf("create pkg:new")
	f := FromPlan(p, fresh, File{Spec: "x.yaml", SpecHash: "h"})
	if f.Lineage != "" {
		t.Fatalf("lineage of a state that was never written: %q", f.Lineage)
	}
	if err := f.Check(p, "h", nil, state.New("x.yaml")); err != nil {
		t.Fatalf("no state yet: %v", err)
	}
	if err := f.Check(p, "h", nil, savedState(t, 1)); err == nil || !strings.Contains(err.Error(), "the state moved (serial 0, now 1)") {
		t.Fatalf("state created meanwhile: %v", err)
	}
}

func TestCheckVars(t *testing.T) {
	f := &File{Vars: VarNames([]string{"b=2", "a=1", "a=3"})}
	if err := f.CheckVars([]string{"a=x", "b=y"}); err != nil {
		t.Fatalf("same names: %v", err)
	}
	if err := f.CheckVars(nil); err == nil || !strings.Contains(err.Error(), "made with --var for a, b") {
		t.Fatalf("missing vars: %v", err)
	}
	if err := (&File{}).CheckVars([]string{"a=1"}); err == nil || !strings.Contains(err.Error(), "made without --var") {
		t.Fatalf("extra vars: %v", err)
	}
	if err := (&File{}).CheckVars(nil); err != nil {
		t.Fatalf("no vars: %v", err)
	}
}
