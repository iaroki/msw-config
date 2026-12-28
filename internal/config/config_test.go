package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/ytree"
)

func tree(t *testing.T, file, s string) *ytree.Node {
	t.Helper()
	n, err := ytree.Parse(file, []byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPrecedenceWithOrigins(t *testing.T) {
	user := Source{Scope: ScopeUser, Name: "user", Path: "config.yaml", Tree: tree(t, "config.yaml", "---\nkind: \"config\"\nversion: 1\nremoval:\n  max_collateral: 1\npackages:\n  apt_cache_ttl: 10\noutput:\n  level: \"debug\"\n")}
	repo := Source{Scope: ScopeRepo, Name: "repo", Path: "msw.yaml", Tree: tree(t, "msw.yaml", "---\nkind: \"config\"\nversion: 1\nremoval:\n  max_collateral: 2\nstate:\n  encrypt: true\n")}
	layer := Source{Scope: ScopeLayer, Name: "layer", Tree: tree(t, "l.yaml", "removal:\n  max_collateral: 3\n")}
	spec := Source{Scope: ScopeSpec, Name: "spec", Tree: tree(t, "s.yaml", "removal:\n  max_collateral: 4\npackages:\n  autoremove: true\n")}
	env := map[string]string{"MSW_PACKAGES_AUTOREMOVE": "false", "MSW_OUTPUT_LEVEL": "trace"}
	r, err := Resolve([]Source{user, repo, layer, spec}, func(k string) string { return env[k] },
		map[string]string{"output.level": "warn"}, map[string]string{"output.level": "-q"})
	if err != nil {
		t.Fatal(err)
	}
	c := r.Config
	if c.Removal.MaxCollateral != 4 || r.Origins["removal.max_collateral"] != "spec (s.yaml:2)" {
		t.Errorf("spec wins: %d %s", c.Removal.MaxCollateral, r.Origins["removal.max_collateral"])
	}
	if c.Packages.AptCacheTTL != 10 || !strings.HasPrefix(r.Origins["packages.apt_cache_ttl"], "user") {
		t.Errorf("user value: %d %s", c.Packages.AptCacheTTL, r.Origins["packages.apt_cache_ttl"])
	}
	if c.Packages.Autoremove || r.Origins["packages.autoremove"] != "env MSW_PACKAGES_AUTOREMOVE" {
		t.Errorf("env wins: %v %s", c.Packages.Autoremove, r.Origins["packages.autoremove"])
	}
	if c.Output.Level != "warn" || r.Origins["output.level"] != "flag -q" {
		t.Errorf("flag wins: %s %s", c.Output.Level, r.Origins["output.level"])
	}
	if !c.State.Encrypt || c.Lint.Enforce != "warn" || r.Origins["lint.enforce"] != "default" {
		t.Errorf("defaults: %+v", c)
	}
}

func TestScopeViolations(t *testing.T) {
	cases := []struct {
		scope Scope
		body  string
		want  string
	}{
		{ScopeRepo, "binaries:\n  sops: \"/tmp/x\"\n", "binaries is not allowed in the repo config"},
		{ScopeRepo, "sources:\n  allow:\n    - \"x\"\n", "sources.allow is not allowed"},
		{ScopeLayer, "state:\n  encrypt: true\n", "state.encrypt is not allowed in the layer settings"},
		{ScopeSpec, "lint:\n  enforce: \"error\"\n", "lint.enforce is not allowed"},
		{ScopeUser, "secrets:\n  require_encrypted: false\n", "secrets.require_encrypted is not allowed in the user config"},
		{ScopeUser, "bogus: 1\n", "unknown setting bogus"},
		{ScopeUser, "output:\n  level: \"loud\"\n", "must be one of"},
		{ScopeUser, "state:\n  backups: \"5\"\n", "expected an integer"},
		{ScopeUser, "output: \"debug\"\n", "f.yaml:1: output: expected a map"},
	}
	for _, c := range cases {
		err := CheckTree(tree(t, "f.yaml", c.body), c.scope, "f.yaml")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: want %q, got %v", c.body, c.want, err)
		}
	}
}

func TestMachines(t *testing.T) {
	for body, want := range map[string]string{
		"machines:\n  www: \"x\"\n":                                   "www: expected a map",
		"machines:\n  www:\n    spec: \"w.yaml\"\n":                   "www: hostname is required",
		"machines:\n  www:\n    hostname: \"\"\n":                     "www.hostname: expected a non-empty string",
		"machines:\n  www:\n    hostname: \"x\"\n    os: \"linux\"\n": "unknown key os",
	} {
		if err := CheckTree(tree(t, "f.yaml", body), ScopeRepo, "f.yaml"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want %q, got %v", body, want, err)
		}
	}
	if err := CheckTree(tree(t, "f.yaml", "machines:\n  www:\n    hostname: \"x\"\n"), ScopeUser, "f.yaml"); err == nil || !strings.Contains(err.Error(), "machines is not allowed in the user config") {
		t.Errorf("user scope: %v", err)
	}
	src := Source{Scope: ScopeRepo, Name: "repo", Path: "msw.yaml", Tree: tree(t, "msw.yaml", "machines:\n  home:\n    hostname: \"www\"\n  a:\n    hostname: \"dup\"\n  b:\n    hostname: \"dup\"\n    spec: \"hosts/b.yaml\"\n")}
	r, err := Resolve([]Source{src}, func(string) string { return "" }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if name, m, ok, err := r.Config.MachineFor("www"); !ok || err != nil || name != "home" || m.Hostname != "www" {
		t.Errorf("MachineFor(www) = %q %+v %v %v", name, m, ok, err)
	}
	if _, _, ok, err := r.Config.MachineFor("nope"); ok || err != nil {
		t.Errorf("MachineFor(nope) = %v %v", ok, err)
	}
	if _, _, _, err := r.Config.MachineFor("dup"); err == nil || !strings.Contains(err.Error(), "machines a, b all have hostname") {
		t.Errorf("MachineFor(dup): %v", err)
	}
	if p, n, err := ParseSetting("machines.host.example.hostname", "x"); err != nil || strings.Join(p, "|") != "machines|host.example|hostname" || n.Value != "x" {
		t.Errorf("ParseSetting: %v %v %v", p, n, err)
	}
	for _, key := range []string{"machines", "machines.www", "machines.www.os"} {
		if _, _, err := ParseSetting(key, "x"); err == nil {
			t.Errorf("ParseSetting(%s) accepted", key)
		}
	}
}

func TestLoadFileWithDecrypts(t *testing.T) {
	p := filepath.Join(t.TempDir(), "msw.yaml")
	enc := "kind: \"config\"\nversion: 1\nmachines:\n  home:\n    hostname: \"ENC[x]\"\nsops:\n  mac: \"m\"\n"
	if err := os.WriteFile(p, []byte(enc), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(p, ScopeRepo); err == nil || !strings.Contains(err.Error(), "SOPS-encrypted") {
		t.Fatalf("LoadFile: %v", err)
	}
	dec := func(string, []byte) ([]byte, error) {
		return []byte("kind: \"config\"\nversion: 1\nmachines:\n  home:\n    hostname: \"www\"\n"), nil
	}
	src, err := LoadFileWith(p, ScopeRepo, dec)
	if err != nil || !src.Encrypted || src.Tree.Lookup("machines", "home", "hostname").Value != "www" || src.Tree.Get("sops") != nil {
		t.Fatalf("LoadFileWith: %+v %v", src, err)
	}
}

func TestEmptySectionIsAllowed(t *testing.T) {
	if err := CheckTree(tree(t, "f.yaml", "output:\nremoval:\n  max_collateral: 1\n"), ScopeUser, "f.yaml"); err != nil {
		t.Fatal(err)
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"---\nkind: \"config\"\nversion: 1\n":     "",
		"---\nkind: \"spec\"\nversion: 1\n":       `expected kind: "config"`,
		"---\nkind: \"config\"\nversion: \"1\"\n": "expected version: 1",
		"---\n- \"a\"\n":                          `expected kind: "config"`,
	}
	for body, want := range cases {
		p := filepath.Join(dir, "c.yaml")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		src, err := LoadFile(p, ScopeRepo)
		if want == "" && (err != nil || src == nil || src.Name != "repo") || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: want %q, got %+v %v", body, want, src, err)
		}
	}
	if src, err := LoadFile(filepath.Join(dir, "missing.yaml"), ScopeUser); src != nil || err != nil {
		t.Errorf("missing file: %+v %v", src, err)
	}
}

func TestFindRepoConfig(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"repo/.git", "repo/a/b"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"msw.yaml", "repo/msw.yaml"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte("---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(filepath.Join(root, "repo", "a"))
	want, _ := filepath.EvalSymlinks(filepath.Join(root, "repo", "msw.yaml"))
	if got, _ := filepath.EvalSymlinks(FindRepoConfig("b")); got != want {
		t.Errorf("relative start: got %q, want %q", got, want)
	}
	if err := os.Remove(filepath.Join(root, "repo", "msw.yaml")); err != nil {
		t.Fatal(err)
	}
	if got := FindRepoConfig(filepath.Join(root, "repo", "a", "b")); got != "" {
		t.Errorf("must stop at the git root, got %q", got)
	}
}

func TestUserConfigPath(t *testing.T) {
	env := map[string]string{"MSW_CONFIG": "/env/c.yaml", "XDG_CONFIG_HOME": "/xdg"}
	getenv := func(k string) string { return env[k] }
	if got := UserConfigPath("/flag.yaml", getenv); got != "/flag.yaml" {
		t.Errorf("flag: %s", got)
	}
	if got := UserConfigPath("", getenv); got != "/env/c.yaml" {
		t.Errorf("env: %s", got)
	}
	delete(env, "MSW_CONFIG")
	if got := UserConfigPath("", getenv); got != "/xdg/msw/config.yaml" {
		t.Errorf("xdg: %s", got)
	}
}

func TestBinaries(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "tool")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	notExe := filepath.Join(dir, "plain")
	if err := os.WriteFile(notExe, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Config{Binaries: map[string]string{"tool": exe}}
	b, err := c.ResolveBinary("tool", func(string) string { return "" })
	if err != nil || b.Path != exe || b.Origin != "binaries.tool" {
		t.Fatalf("override: %+v %v", b, err)
	}
	b, err = c.ResolveBinary("tool", func(k string) string {
		if k == "MSW_BIN_TOOL" {
			return notExe
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("env override must be checked: %+v %v", b, err)
	}
	c.Binaries["missing"] = filepath.Join(dir, "nope")
	if err := c.CheckBinaries(func(string) string { return "" }); err == nil {
		t.Fatal("missing override must fail")
	}
}

func TestDirDefaultsFollowXDG(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	r, err := Resolve(nil, getenv, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Config.Log.Dir != "~/.local/state/msw/logs" || r.Config.Sources.CacheDir != "~/.cache/msw/sources" || r.Origins["log.dir"] != "default" {
		t.Errorf("home defaults: %q %q %q", r.Config.Log.Dir, r.Config.Sources.CacheDir, r.Origins["log.dir"])
	}
	env["XDG_STATE_HOME"], env["XDG_CACHE_HOME"] = "/xs", "/xc"
	if r, err = Resolve(nil, getenv, nil, nil); err != nil {
		t.Fatal(err)
	}
	if r.Config.Log.Dir != "/xs/msw/logs" || r.Config.Sources.CacheDir != "/xc/msw/sources" || StateDir(getenv) != "/xs/msw" {
		t.Errorf("XDG defaults: %q %q %q", r.Config.Log.Dir, r.Config.Sources.CacheDir, StateDir(getenv))
	}
}
