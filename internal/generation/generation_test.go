package generation

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"msw/internal/resource"
	"msw/internal/state"
)

func snap(base string, files map[string]string, st *state.State, verb string) *Snapshot {
	s := &Snapshot{Files: map[string]File{}, Now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	for rel, body := range files {
		s.Files[filepath.Join(base, rel)] = File{Data: []byte(body), Mode: 0o644}
	}
	s.Verb, s.Scope, s.Reproducible = verb, ScopeFull, true
	s.Spec = SpecInfo{Path: filepath.Join(base, "debian.yaml")}
	s.State = StateInfo{Path: filepath.Join(base, "debian.state.yaml"), Serial: 1}
	if st != nil {
		s.StateBytes = st.Marshal()
	}
	return s
}

func stateWith(addrs map[string]resource.Attrs) *state.State {
	st := state.New("debian.yaml")
	for a, attrs := range addrs {
		ad, _ := resource.ParseAddress(a)
		st.Set(ad, attrs)
	}
	return st
}

func TestRecordListDedupPruneGC(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: filepath.Join(dir, "gen")}
	repo := filepath.Join(dir, "repo")
	st1 := stateWith(map[string]resource.Attrs{"packages.system:htop": {"version": "1"}})
	m1, err := s.Record(snap(repo, map[string]string{"debian.yaml": "v1", "files/zshrc": "z"}, st1, "apply"))
	if err != nil {
		t.Fatal(err)
	}
	if m1.Number != 1 || m1.Spec.Base != repo || len(m1.Inputs) != 2 || m1.Inputs[0].Path != "debian.yaml" {
		t.Fatalf("manifest: %+v", m1)
	}
	st2 := stateWith(map[string]resource.Attrs{"packages.system:htop": {"version": "2"}, "files:~/.zshrc": {"sha256": "x"}})
	if _, err := s.Record(snap(repo, map[string]string{"debian.yaml": "v2", "files/zshrc": "z"}, st2, "apply")); err != nil {
		t.Fatal(err)
	}
	objs, _ := os.ReadDir(filepath.Join(s.Dir, "objects"))
	if len(objs) != 5 {
		t.Fatalf("zshrc must be stored once: %d objects", len(objs))
	}
	if fi, _ := os.Stat(s.Dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("store mode %v", fi.Mode())
	}
	ms, err := s.List()
	if err != nil || len(ms) != 2 || ms[1].Number != 2 {
		t.Fatalf("list: %v %v", ms, err)
	}
	a, _ := s.StateOf(ms[0])
	b, _ := s.StateOf(ms[1])
	got := strings.Join(DiffResources(a, b), "\n")
	if got != "+ files:~/.zshrc\n~ packages.system:htop: version: 1 -> 2" {
		t.Fatalf("resource diff:\n%s", got)
	}
	d, err := DiffInputs(s, ms[0], ms[1])
	if err != nil || !strings.Contains(d, "-v1") || !strings.Contains(d, "+v2") || strings.Contains(d, "zshrc") {
		t.Fatalf("input diff:\n%s %v", d, err)
	}
	removed, err := s.Prune(1)
	if err != nil || len(removed) != 1 || removed[0] != 1 {
		t.Fatalf("prune: %v %v", removed, err)
	}
	objs, _ = os.ReadDir(filepath.Join(s.Dir, "objects"))
	if len(objs) != 3 {
		t.Fatalf("gc kept %d objects", len(objs))
	}
	if _, err := s.Load(1); err == nil {
		t.Fatal("pruned generation still loads")
	}
}

func TestExportAndOrigin(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: filepath.Join(dir, "gen")}
	repo := filepath.Join(dir, "repo")
	sn := snap(repo, map[string]string{"debian.yaml": "spec", "layers/x.yaml": "layer"}, nil, "apply")
	sn.Files[filepath.Join(dir, "shared", "y.yaml")] = File{Data: []byte("shared"), Mode: 0o600}
	m, err := s.Record(sn)
	if err != nil {
		t.Fatal(err)
	}
	if m.Spec.Base != dir {
		t.Fatalf("base %s", m.Spec.Base)
	}
	out := filepath.Join(t.TempDir(), "export")
	root, err := s.Export(m, out)
	if err != nil {
		t.Fatal(err)
	}
	if root != filepath.Join(out, "repo", "debian.yaml") {
		t.Fatalf("root %s", root)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "shared", "y.yaml")); string(b) != "shared" {
		t.Fatal("input outside the repo not exported")
	}
	if fi, _ := os.Stat(filepath.Join(out, "shared", "y.yaml")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if got := Origin(m, out)(filepath.Join(out, "repo", "files", "a")); got != filepath.Join(repo, "files", "a") {
		t.Fatalf("origin %s", got)
	}
}

func TestManifestPassesYamllint(t *testing.T) {
	bin, err := exec.LookPath("yamllint")
	if err != nil {
		t.Skip("yamllint is not installed")
	}
	dir := t.TempDir()
	s := &Store{Dir: filepath.Join(dir, "gen")}
	sn := snap(filepath.Join(dir, "repo"), map[string]string{"debian.yaml": "x"}, stateWith(nil), "apply")
	sn.Changes = []Change{{Addr: "files:~/.zshrc", Action: "create", Label: "copy", Result: "ok"}}
	if _, err := s.Record(sn); err != nil {
		t.Fatal(err)
	}
	cfg, _ := filepath.Abs("../../.yamllint")
	out, err := exec.Command(bin, "-c", cfg, filepath.Join(s.Dir, "000001.yaml")).CombinedOutput()
	if err != nil {
		t.Fatalf("yamllint: %v\n%s", err, out)
	}
}

func TestMove(t *testing.T) {
	sd := t.TempDir()
	s := &Store{Dir: DirFor(sd, "/r/a.state.yaml")}
	if _, err := s.Record(snap("/r", map[string]string{"a.yaml": "x"}, nil, "apply")); err != nil {
		t.Fatal(err)
	}
	if err := state.MoveDataDirs(sd, "/r/a.state.yaml", "/r/b.state.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Store{Dir: DirFor(sd, "/r/b.state.yaml")}).Load(1); err != nil {
		t.Fatal(err)
	}
}
