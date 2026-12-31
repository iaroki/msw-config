package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/generation"
	"msw/internal/state"
)

func genSpec(e *env, pkgs []string, motd string) string {
	e.t.Helper()
	writeTestFile(e.t, filepath.Join(e.dir, "files", "motd"), motd)
	writeTestFile(e.t, filepath.Join(e.dir, "files", "vimrc"), "set nu\n")
	var b strings.Builder
	b.WriteString("packages:\n  system:\n    install:\n")
	for _, p := range pkgs {
		b.WriteString("      - \"" + p + "\"\n")
	}
	b.WriteString("files:\n  user:\n    files/motd: \"~/.motd\"\n    files/vimrc:\n      dest: \"~/.vimrc\"\n      method: \"symlink\"\n")
	return e.spec(b.String())
}

func genStore(t *testing.T, sp string) *generation.Store {
	return &generation.Store{Dir: generation.DirFor(config.StateDir(os.Getenv), state.PathFor(sp))}
}

func TestGenerationsAndRollback(t *testing.T) {
	e, home := addEnv(t)
	sp := genSpec(e, []string{"htop"}, "v1\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply v1: %d\n%s", code, out)
	}
	sp = genSpec(e, []string{"htop", "jq"}, "v2\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply v2: %d\n%s", code, out)
	}
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("noop apply: %d\n%s", code, out)
	}

	out, code := e.run("generations", "-s", sp)
	if code != 0 || !strings.Contains(out, "   1  ") || !strings.Contains(out, "   2  ") || strings.Contains(out, "   3  ") || !strings.Contains(out, "+3 ~0 -0") {
		t.Fatalf("list (a noop apply records nothing): %d\n%s", code, out)
	}
	out, code = e.run("generations", "show", "-s", sp, "2")
	if code != 0 || !strings.Contains(out, "create  packages.system:jq") || !strings.Contains(out, "debian.yaml") || !strings.Contains(out, "files/motd") {
		t.Fatalf("show: %d\n%s", code, out)
	}
	out, code = e.run("generations", "diff", "-s", sp, "1", "2")
	if code != 0 || !strings.Contains(out, "+ packages.system:jq") || !strings.Contains(out, "-v1") || !strings.Contains(out, "+v2") || !strings.Contains(out, `+      - "jq"`) {
		t.Fatalf("diff: %d\n%s", code, out)
	}

	out, code = e.run("rollback", "-s", sp)
	if code != 0 || !strings.Contains(out, "Restored generation 1") {
		t.Fatalf("rollback: %d\n%s", code, out)
	}
	if e.apt.Has("jq") || !e.apt.Has("htop") {
		t.Fatal("rollback must remove jq and keep htop")
	}
	if got := readTestFile(t, filepath.Join(home, ".motd")); got != "v1\n" {
		t.Fatalf("motd %q", got)
	}
	if target, _ := os.Readlink(filepath.Join(home, ".vimrc")); target != filepath.Join(e.dir, "files", "vimrc") {
		t.Fatalf("symlink must point at the repo, got %s", target)
	}
	if readTestFile(t, sp) == "" || !strings.Contains(readTestFile(t, sp), "jq") {
		t.Fatal("rollback must not touch the repo")
	}
	m, err := genStore(t, sp).Load(3)
	if err != nil || m.Verb != "rollback" || m.RollbackOf != 1 {
		t.Fatalf("rollback generation: %+v %v", m, err)
	}

	out, code = e.run("plan", "-s", sp, "--generation", "1", "--detailed-exitcode")
	if code != 0 || !strings.Contains(out, "No changes") {
		t.Fatalf("plan --generation 1 after rollback: %d\n%s", code, out)
	}
	if out, code := e.run("apply", "-s", sp); code != 0 || !e.apt.Has("jq") {
		t.Fatalf("apply after rollback: %d\n%s", code, out)
	}
	if got := readTestFile(t, filepath.Join(home, ".motd")); got != "v2\n" {
		t.Fatalf("motd %q", got)
	}

	dir := filepath.Join(e.dir, "export")
	if out, code := e.run("generations", "export", "-s", sp, "1", dir); code != 0 || !strings.Contains(out, "the root spec is "+filepath.Join(dir, "debian.yaml")) {
		t.Fatalf("export: %d\n%s", code, out)
	}
	if got := readTestFile(t, filepath.Join(dir, "files", "motd")); got != "v1\n" {
		t.Fatalf("exported motd %q", got)
	}

	out, code = e.run("generations", "prune", "-s", sp, "--keep", "2")
	if code != 0 || !strings.Contains(out, "Deleted 2 generation(s)") {
		t.Fatalf("prune: %d\n%s", code, out)
	}
	if nums, _ := genStore(t, sp).Numbers(); len(nums) != 2 || nums[0] != 3 {
		t.Fatalf("after prune: %v", nums)
	}
	if out, code := e.run("generations", "rm", "-s", sp, "3"); code != 0 {
		t.Fatalf("rm: %d\n%s", code, out)
	}
	if out, code := e.run("generations", "show", "-s", sp, "3"); code == 0 || !strings.Contains(out, "generation 3 does not exist") {
		t.Fatalf("show removed: %d\n%s", code, out)
	}
}

func TestGenerationWithBrokenSpecAndSavedPlan(t *testing.T) {
	e, _ := addEnv(t)
	sp := genSpec(e, []string{"htop"}, "v1\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	e.apt.Uninstall("htop")
	if err := os.WriteFile(sp, []byte("---\nkind: \"spec\"\nversion: 1\npackages: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code := e.run("plan", "-s", sp, "--generation", "1")
	if code != 0 || !strings.Contains(out, "htop") || !strings.Contains(out, "drift: missing on system") {
		t.Fatalf("plan --generation with a broken spec: %d\n%s", code, out)
	}
	if out, code := e.run("generations", "-s", sp); code != 0 || !strings.Contains(out, "   1  ") {
		t.Fatalf("list with a broken spec: %d\n%s", code, out)
	}
	pf := filepath.Join(e.dir, "plan.yaml")
	if out, code := e.run("plan", "-s", sp, "--generation", "1", "--out", pf); code != 0 {
		t.Fatalf("plan --out: %d\n%s", code, out)
	}
	data := readTestFile(t, pf)
	if !strings.Contains(data, "generation: 1") || !strings.Contains(data, "spec: \""+sp+"\"") || !strings.Contains(data, state.PathFor(sp)) {
		t.Fatalf("plan file:\n%s", data)
	}
	if out, code := e.run("apply", pf, "--generation", "1"); code == 0 || !strings.Contains(out, "records --generation") {
		t.Fatalf("locked flag: %d\n%s", code, out)
	}
	if out, code := e.run("apply", pf); code != 0 || !e.apt.Has("htop") {
		t.Fatalf("apply saved plan: %d\n%s", code, out)
	}
}

func TestRollbackRefusesPartialAndRecordsFailures(t *testing.T) {
	e, _ := addEnv(t)
	sp := genSpec(e, []string{"htop"}, "v1\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	sp = genSpec(e, []string{"htop", "jq"}, "v1\n")
	if out, code := e.run("apply", "-s", sp, "packages.system:jq"); code != 0 {
		t.Fatalf("targeted apply: %d\n%s", code, out)
	}
	out, code := e.run("rollback", "-s", sp, "2")
	if code == 0 || !strings.Contains(out, "generation 2 applied only part of the spec (target packages.system:jq)") || !strings.Contains(out, "generation 1 applied the whole spec") {
		t.Fatalf("partial: %d\n%s", code, out)
	}
	if out, code := e.run("rollback", "-s", sp, "2", "--force"); code != 0 {
		t.Fatalf("forced: %d\n%s", code, out)
	}

	sp = genSpec(e, []string{"htop", "jq", "broken"}, "v1\n")
	e.apt.Unavailable["broken"] = true
	if _, code := e.run("apply", "-s", sp); code == 0 {
		t.Fatal("apply must fail")
	}
	nums, _ := genStore(t, sp).Numbers()
	m, err := genStore(t, sp).Load(nums[len(nums)-1])
	if err != nil || m.Counts.Failed != 1 {
		t.Fatalf("failed apply must be recorded: %+v %v", m, err)
	}
}

func TestGenerationsDisabledAndEncrypted(t *testing.T) {
	e, _ := addEnv(t)
	writeTestFile(t, filepath.Join(e.dir, "config", "msw", "config.yaml"), "---\nkind: \"config\"\nversion: 1\ngenerations:\n  enabled: false\n")
	sp := genSpec(e, []string{"htop"}, "v1\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if nums, _ := genStore(t, sp).Numbers(); len(nums) != 0 {
		t.Fatalf("disabled history recorded %v", nums)
	}
	if out, _ := e.run("generations", "-s", sp); !strings.Contains(out, "No generations yet") {
		t.Fatalf("empty list:\n%s", out)
	}
	if out, code := e.run("rollback", "-s", sp); code == 0 || !strings.Contains(out, "no earlier generation") {
		t.Fatalf("rollback without history: %d\n%s", code, out)
	}
}

func TestGenerationsWithEncryptedState(t *testing.T) {
	e := newEncryptedEnv(t)
	e.apt.Available["htop"] = []string{"3.3.0-1"}
	e.apt.Available["jq"] = []string{"1.7.1-1"}
	head := "settings:\n  state:\n    encrypt: true\npackages:\n  system:\n    install:\n      - \"htop\"\n"
	sp := e.spec(head)
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	sp = e.spec(head + "      - \"jq\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	store := genStore(t, sp)
	raw := readTestFile(t, filepath.Join(store.Dir, "000002.yaml"))
	if !strings.Contains(raw, "sops:") || strings.Contains(raw, "packages.system:jq") {
		t.Fatalf("manifest not encrypted:\n%s", raw)
	}
	ents, _ := os.ReadDir(filepath.Join(store.Dir, "objects"))
	for _, en := range ents {
		if strings.Contains(readTestFile(t, filepath.Join(store.Dir, "objects", en.Name())), "1.7.1-1") {
			t.Fatalf("object %s holds plaintext state", en.Name())
		}
	}
	out, code := e.run("generations", "diff", "-s", sp, "1", "2", "--resources-only")
	if code != 0 || !strings.Contains(out, "+ packages.system:jq") {
		t.Fatalf("diff: %d\n%s", code, out)
	}
	if out, code := e.run("rollback", "-s", sp); code != 0 || e.apt.Has("jq") {
		t.Fatalf("rollback: %d\n%s", code, out)
	}
	t.Setenv("SOPS_AGE_KEY", "")
	if out, _ := e.run("generations", "-s", sp); !strings.Contains(out, "(encrypted; no key)") {
		t.Fatalf("list without key:\n%s", out)
	}
}

func TestRollbackUsesRepoSpecNameForStatePath(t *testing.T) {
	e, _ := addEnv(t)
	custom := filepath.Join(e.dir, "custom", "host.state.yaml")
	userConfig(t, e, "state_paths:\n  old: \""+custom+"\"\n")
	sp := e.spec("name: \"old\"\n" + "packages:\n  system:\n    install:\n      - \"htop\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	userConfig(t, e, "state_paths:\n  new: \""+custom+"\"\n")
	sp = e.spec("name: \"new\"\n" + "packages:\n  system:\n    install:\n      - \"htop\"\n      - \"jq\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if out, code := e.run("rollback", "-s", sp); code != 0 || e.apt.Has("jq") {
		t.Fatalf("rollback: %d\n%s", code, out)
	}
	if exists(state.PathFor(sp)) {
		t.Fatal("rollback used a state file other than the one its history belongs to")
	}
}

func TestGenerationRecordsLinkedSourceFiles(t *testing.T) {
	e, home := addEnv(t)
	writeTestFile(t, filepath.Join(e.dir, "shared", "foo"), "shared\n")
	writeTestFile(t, filepath.Join(e.dir, "files", "cfg", "bar"), "bar\n")
	if err := os.Symlink(filepath.Join("..", "..", "shared", "foo"), filepath.Join(e.dir, "files", "cfg", "foo")); err != nil {
		t.Fatal(err)
	}
	sp := e.spec("files:\n  user:\n    files/cfg/: \"~/.config/cfg/\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(e.dir, "files", "cfg", "bar")); err != nil {
		t.Fatal(err)
	}
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if out, code := e.run("rollback", "-s", sp); code != 0 {
		t.Fatalf("rollback: %d\n%s", code, out)
	}
	for _, f := range []string{"foo", "bar"} {
		if _, err := os.Stat(filepath.Join(home, ".config", "cfg", f)); err != nil {
			t.Errorf("rollback lost %s: %v", f, err)
		}
	}
}
