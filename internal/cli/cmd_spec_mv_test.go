package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"msw/internal/secrets"
)

func userConfig(t *testing.T, e *env, body string) string {
	t.Helper()
	return writeTestFile(t, filepath.Join(e.dir, "config", "msw", "config.yaml"), "---\nkind: \"config\"\nversion: 1\nrepo: \""+e.dir+"\"\n"+body)
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestSpecMvToHostname(t *testing.T) {
	e := newEnv(t)
	e.facts.Hostname = "newname"
	cfg := userConfig(t, e, "# laptop alias\nspecs:\n  laptop: \"www.yaml\"\nskip:\n  www:\n    - \"dconf\"\n")
	sp := writeTestFile(t, filepath.Join(e.dir, "www.yaml"), "---\nkind: \"spec\"\nversion: 1\nname: \"www\"  # this machine\npackages:\n  system:\n    install:\n      - \"htop\"\n")
	if out, code := e.run("apply", "-s", sp); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if out, code := e.run("plan"); code != 1 || !strings.Contains(out, "msw spec mv") {
		t.Fatalf("discovery before the rename: %d\n%s", code, out)
	}
	if out, code := e.run("spec", "mv", "www"); code != 1 || !strings.Contains(out, "accepts 2 arg(s)") {
		t.Fatalf("spec mv without a target name: %d\n%s", code, out)
	}
	out, code := e.run("spec", "mv", "www", "newname", "--dry-run")
	if code != 0 || !strings.Contains(out, "Would rename "+sp+" to newname.yaml") || !strings.Contains(out, "Would update specs.laptop, skip.www (now skip.newname)") {
		t.Fatalf("dry run: %d\n%s", code, out)
	}
	if !exists(sp) || exists(filepath.Join(e.dir, "newname.yaml")) {
		t.Fatal("dry run changed files")
	}
	out, code = e.run("spec", "mv", "www", "newname")
	if code != 0 {
		t.Fatalf("spec mv: %d\n%s", code, out)
	}
	for _, want := range []string{"Renamed " + sp + " to newname.yaml", "Set name: \"newname\" in newname.yaml", "Renamed " + filepath.Join(e.dir, "www.state.yaml") + " to newname.state.yaml"} {
		if !strings.Contains(out, want) {
			t.Fatalf("spec mv output lacks %q:\n%s", want, out)
		}
	}
	if exists(sp) || exists(filepath.Join(e.dir, "www.state.yaml")) || !exists(filepath.Join(e.dir, "newname.state.yaml")) {
		t.Fatal("files not renamed")
	}
	if got := readTestFile(t, filepath.Join(e.dir, "newname.yaml")); !strings.Contains(got, "name: \"newname\"  # this machine\n") {
		t.Fatalf("name not rewritten:\n%s", got)
	}
	got := readTestFile(t, cfg)
	for _, want := range []string{"# laptop alias\nspecs:\n  laptop: \"newname.yaml\"", "skip:\n  newname:\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("user config lacks %q:\n%s", want, got)
		}
	}
	if out, code := e.run("plan", "--detailed-exitcode"); code != 0 || !strings.Contains(out, "No changes") {
		t.Fatalf("plan after the rename: %d\n%s", code, out)
	}
	if out, code := e.run("generations"); code != 0 || !strings.Contains(out, "   1  ") {
		t.Fatalf("generations must follow the rename: %d\n%s", code, out)
	}
	if out, code := e.run("spec", "mv", "newname", "newname"); code != 1 || !strings.Contains(out, "is already named newname") {
		t.Fatalf("rename onto itself: %d\n%s", code, out)
	}
	if out, code := e.run("spec", "mv", "newname", "../x"); code != 1 || !strings.Contains(out, "not a spec name") {
		t.Fatalf("path as target: %d\n%s", code, out)
	}
}

func TestSpecMvUpdatesMachines(t *testing.T) {
	e := newEnv(t)
	userConfig(t, e, "")
	repoCfg := writeTestFile(t, filepath.Join(e.dir, "msw.yaml"), "---\nkind: \"config\"\nversion: 1\nmachines:\n  # main box\n  home:\n    hostname: \"debian\"\n  work:\n    hostname: \"dukebook\"\n    spec: \"hosts/work.yaml\"\n")
	writeTestFile(t, filepath.Join(e.dir, "home.yaml"), "---\nkind: \"spec\"\nversion: 1\n")
	writeTestFile(t, filepath.Join(e.dir, "hosts", "work.yaml"), "---\nkind: \"spec\"\nversion: 1\n")
	if out, code := e.run("spec", "mv", "home", "office"); code != 0 || !strings.Contains(out, "Updated machines.home (now machines.office) in "+repoCfg) {
		t.Fatalf("spec mv home: %d\n%s", code, out)
	}
	if out, code := e.run("spec", "mv", filepath.Join(e.dir, "hosts", "work.yaml"), "corp"); code != 0 || !strings.Contains(out, "Updated machines.work.spec") {
		t.Fatalf("spec mv work: %d\n%s", code, out)
	}
	got := readTestFile(t, repoCfg)
	for _, want := range []string{"  # main box\n  office:\n    hostname: \"debian\"\n", "    spec: \"hosts/corp.yaml\"\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("msw.yaml lacks %q:\n%s", want, got)
		}
	}
	if out, code := e.run("config", "path"); code != 0 || !strings.Contains(out, "spec: office.yaml") {
		t.Fatalf("discovery through machines: %d\n%s", code, out)
	}
}

func TestEncryptedRepoConfig(t *testing.T) {
	e := newEncryptedEnv(t)
	writeTestFile(t, filepath.Join(e.dir, ".sops.yaml"), "---\ncreation_rules:\n  - path_regex: \"(^|/)msw\\\\.yaml$\"\n    encrypted_regex: \"^hostname$\"\n    age: \""+ageRecipient(t)+"\"\n")
	userConfig(t, e, "")
	p := filepath.Join(e.dir, "msw.yaml")
	plain := "---\nkind: \"config\"\nversion: 1\nmachines:\n  home:\n    hostname: \"debian\"\n"
	enc, err := secrets.EncryptYAML([]byte(plain), nil, secrets.EncryptOptions{FilePath: p, UnencryptedRegex: "^(kind|version)$"})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, p, string(enc))
	if raw := readTestFile(t, p); strings.Contains(raw, "debian") || !strings.Contains(raw, "ENC[") {
		t.Fatalf("hostname not encrypted:\n%s", raw)
	}
	writeTestFile(t, filepath.Join(e.dir, "home.yaml"), "---\nkind: \"spec\"\nversion: 1\npackages:\n  system:\n    install:\n      - \"htop\"\n")
	key := os.Getenv("SOPS_AGE_KEY")
	t.Setenv("SOPS_AGE_KEY", "")
	if out, code := e.run("plan"); code != 1 || !strings.Contains(out, "msw.yaml: Failed to get the data key") {
		t.Fatalf("plan without the age key: %d\n%s", code, out)
	}
	t.Setenv("SOPS_AGE_KEY", key)
	if out, code := e.run("plan"); code != 0 || !strings.Contains(out, "+ htop") {
		t.Fatalf("plan through encrypted msw.yaml: %d\n%s", code, out)
	}
	if out, code := e.run("config", "set", "lint.enforce", "error", "--repo"); code != 1 || !strings.Contains(out, "SOPS-encrypted") {
		t.Fatalf("config set on encrypted msw.yaml: %d\n%s", code, out)
	}
	if out, code := e.run("spec", "mv", "home", "office"); code != 0 || !strings.Contains(out, "msw.yaml is SOPS-encrypted and msw does not edit it: rename machines.home to machines.office with msw secret edit") {
		t.Fatalf("spec mv with encrypted msw.yaml: %d\n%s", code, out)
	}
}

func ageRecipient(t *testing.T) string {
	t.Helper()
	id, err := age.ParseX25519Identity(os.Getenv("SOPS_AGE_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	return id.Recipient().String()
}

func TestInitSpecName(t *testing.T) {
	e := newEnv(t)
	isolateAge(t, e)
	dir := filepath.Join(e.dir, "repo")
	e.interactive()
	out, code := e.runIn("office\n", "init", dir)
	if code != 0 || !strings.Contains(out, "Spec name for this machine (debian) [debian]: ") || !strings.Contains(out, "create  office.yaml") {
		t.Fatalf("init: %d\n%s", code, out)
	}
	if got := readTestFile(t, filepath.Join(dir, "office.yaml")); !strings.Contains(got, "name: \"office\"") {
		t.Fatalf("spec name:\n%s", got)
	}
	if got := readTestFile(t, filepath.Join(dir, "msw.yaml")); !strings.Contains(got, "machines:\n  office:\n    hostname: \"debian\"\n") {
		t.Fatalf("msw.yaml lacks the machine:\n%s", got)
	}
	if got := readTestFile(t, filepath.Join(dir, ".sops.yaml")); !strings.Contains(got, `path_regex: "(^|/)msw\\.yaml$"`) || !strings.Contains(got, `encrypted_regex: "^hostname$"`) {
		t.Fatalf(".sops.yaml lacks the msw.yaml rule:\n%s", got)
	}
	yamllintFiles(t, filepath.Join(dir, ".yamllint"), filepath.Join(dir, "msw.yaml"), filepath.Join(dir, ".sops.yaml"))
	t.Chdir(dir)
	if out, code := e.run("config", "path"); code != 0 || !strings.Contains(out, "spec: office.yaml") {
		t.Fatalf("discovery after init: %d\n%s", code, out)
	}
	if out, code := e.runIn("\n", "init", dir); code != 0 || !strings.Contains(out, "[office]: ") || !strings.Contains(out, "skip    office.yaml (already exists)") || !strings.Contains(out, "skip    msw.yaml machines.office (already maps debian)") || strings.Contains(out, "create  ") {
		t.Fatalf("second init: %d\n%s", code, out)
	}

	t.Setenv("MSW_AUTO", "1")
	e.facts.Hostname = "laptop"
	if out, code := e.run("init", dir, "--name", "travel.yaml"); code != 0 || !strings.Contains(out, "create  travel.yaml") || !strings.Contains(out, "update  msw.yaml (machines.travel)") {
		t.Fatalf("init --name: %d\n%s", code, out)
	}
	if got := readTestFile(t, filepath.Join(dir, "msw.yaml")); !strings.Contains(got, "  travel:\n    hostname: \"laptop\"\n") {
		t.Fatalf("msw.yaml lacks the second machine:\n%s", got)
	}
	if out, code := e.run("init", dir, "--name", "a/b"); code != 1 || !strings.Contains(out, "not a spec name") {
		t.Fatalf("init --name a/b: %d\n%s", code, out)
	}
}

func TestHostnameChangeHint(t *testing.T) {
	a := newAcc(t)
	userConfig(t, a.env, "")
	sp := a.write("debian.yaml", "---\nkind: \"spec\"\nversion: 1\nsystem:\n  hostname: \"work\"\n")
	if out := a.mustApply(sp); !strings.Contains(out, "note: the hostname is now work and msw finds specs by hostname; rename the spec with \"msw spec mv "+sp+" work\"") {
		t.Fatalf("no hint:\n%s", out)
	}
	a.write("msw.yaml", "---\nkind: \"config\"\nversion: 1\nmachines:\n  debian:\n    hostname: \"debian\"\n")
	sp = a.write("debian.yaml", "---\nkind: \"spec\"\nversion: 1\nsystem:\n  hostname: \"home\"\n")
	if out := a.mustApply(sp); !strings.Contains(out, "note: the hostname is now home; set machines.debian.hostname to \"home\" in "+filepath.Join(a.dir, "msw.yaml")) {
		t.Fatalf("no machines hint:\n%s", out)
	}
	a.write("msw.yaml", "---\nkind: \"config\"\nversion: 1\nmachines:\n  debian:\n    hostname: \"office\"\n")
	sp = a.write("debian.yaml", "---\nkind: \"spec\"\nversion: 1\nsystem:\n  hostname: \"office\"\n")
	if out := a.mustApply(sp); strings.Contains(out, "note: the hostname") {
		t.Fatalf("hint although msw.yaml already maps the new hostname:\n%s", out)
	}
}
