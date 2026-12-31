package spec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/facts"
)

var debianFacts = facts.Facts{OS: "linux", Distro: "debian", Codename: "trixie", Version: "13", Arch: "amd64", Desktop: "gnome", Hostname: "debian", User: "tester", Home: "/home/tester", SystemPM: "apt"}

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func load(t *testing.T, dir, name string, f facts.Facts) (*Spec, error) {
	t.Helper()
	return Load(context.Background(), filepath.Join(dir, name), Options{Facts: f, Env: func(k string) (string, bool) {
		if k == "EDITOR" {
			return "nvim", true
		}
		return "", false
	}})
}

func TestExampleWorkstation(t *testing.T) {
	dir, _ := filepath.Abs("../../examples/workstation")
	s, err := load(t, dir, "debian.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	if is := Validate(s, debianFacts); is.HasErrors() {
		t.Fatal(is.Err())
	}
	if s.Repos.Apt["hashicorp"].Suites != "trixie" {
		t.Errorf("facts interpolation: %q", s.Repos.Apt["hashicorp"].Suites)
	}
	if s.Users[0].Name != "msytnyk" {
		t.Errorf("vars interpolation: %q", s.Users[0].Name)
	}
	found7z := false
	for _, p := range s.Packages.System.Install {
		if p.Name == "7zip" {
			found7z = true
		}
		if p.Name == "p7zip-plugins" {
			t.Error("fedora name leaked on debian")
		}
	}
	if !found7z {
		t.Error("per-distro item missing")
	}
	if s.Packages.Brew == nil || !s.Packages.Brew.Init {
		t.Fatal("brew layer not merged")
	}
	for _, p := range s.Packages.Brew.Install {
		if p.Name == "pass" {
			t.Error("darwin-only item kept on linux")
		}
	}
	if len(s.Dconf) == 0 {
		t.Error("gnome layer not merged")
	}
	if got := s.Dconf["/org/gnome/settings-daemon/plugins/media-keys/custom-keybindings/custom0"]["command"].Value; got != "alacritty" {
		t.Errorf("layer var: %q", got)
	}
	e, ok := s.Files.System["files/keyd/default.conf"]
	if !ok || e.Src.Path != filepath.Join(dir, "files/keyd/default.conf") {
		t.Errorf("file source: %+v", e)
	}
	if s.Downloads["lazygit"].GitHub != "jesseduffield/lazygit" || s.Git["~/.tmux/plugins/tpm"].Ref != "v3.1.0" {
		t.Errorf("dev-tools layer not merged: %+v %+v", s.Downloads, s.Git)
	}
	if sc := s.Scripts["tpm-plugins"]; len(sc.WatchSrc) != 1 || sc.WatchSrc[0].Path != filepath.Join(dir, "files/tmux/tmux.conf") {
		t.Errorf("script watch source: %+v", sc.WatchSrc)
	}
	fedora := debianFacts
	fedora.Distro, fedora.Version, fedora.Codename, fedora.SystemPM = "fedora", "42", "", "dnf5"
	sf, err := load(t, dir, "fedora.yaml", fedora)
	if err != nil {
		t.Fatal(err)
	}
	if is := Validate(sf, fedora); is.HasErrors() {
		t.Fatal(is.Err())
	}
	if sf.Edits["/etc/dnf/dnf.conf"].Format != "ini" {
		t.Errorf("fedora edits: %+v", sf.Edits)
	}
	// Without GNOME, the conditional include is skipped.
	noGnome := debianFacts
	noGnome.Desktop = ""
	s2, err := load(t, dir, "debian.yaml", noGnome)
	if err != nil {
		t.Fatal(err)
	}
	if len(s2.Dconf) != 0 {
		t.Error("gnome layer included without gnome")
	}
}

func TestMatchMismatch(t *testing.T) {
	dir, _ := filepath.Abs("../../examples/workstation")
	_, err := load(t, dir, "macbook.yaml", debianFacts)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("want match error, got %v", err)
	}
}

func TestKinds(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"layer.yaml":       "---\nkind: \"layer\"\nversion: 1\n",
		"nokind.yaml":      "---\nversion: 1\n",
		"x.state.yaml":     "---\nkind: \"state\"\nversion: 1\n",
		"inc-spec.yaml":    "---\nkind: \"spec\"\nversion: 1\ninclude:\n  - \"other.yaml\"\n",
		"other.yaml":       "---\nkind: \"spec\"\nversion: 1\n",
		"future.yaml":      "---\nkind: \"spec\"\nversion: 2\n",
		"layer-match.yaml": "---\nkind: \"spec\"\nversion: 1\ninclude:\n  - \"lm.yaml\"\n",
		"lm.yaml":          "---\nkind: \"layer\"\nversion: 1\nmatch: { os: \"linux\" }\n",
	})
	cases := map[string]string{
		"layer.yaml":       "layers cannot be applied",
		"nokind.yaml":      "missing kind",
		"x.state.yaml":     "is a state file",
		"inc-spec.yaml":    "a spec cannot be included",
		"future.yaml":      "newer than this msw supports",
		"layer-match.yaml": "match is allowed only in specs",
	}
	for f, want := range cases {
		_, err := load(t, dir, f, debianFacts)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", f, want, err)
		}
	}
}

func TestIncludeCycleAndDiamond(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml":   "---\nkind: \"spec\"\nversion: 1\ninclude:\n  - \"a.yaml\"\n",
		"a.yaml":      "---\nkind: \"layer\"\nversion: 1\ninclude:\n  - \"b.yaml\"\n",
		"b.yaml":      "---\nkind: \"layer\"\nversion: 1\ninclude:\n  - \"a.yaml\"\n",
		"d.yaml":      "---\nkind: \"spec\"\nversion: 1\ninclude:\n  - \"l/*.yaml\"\n",
		"l/1.yaml":    "---\nkind: \"layer\"\nversion: 1\ninclude:\n  - \"../common.yaml\"\npackages:\n  system:\n    install:\n      - \"a\"\n",
		"l/2.yaml":    "---\nkind: \"layer\"\nversion: 1\ninclude:\n  - \"../common.yaml\"\npackages:\n  system:\n    install:\n      - \"b\"\n",
		"common.yaml": "---\nkind: \"layer\"\nversion: 1\npackages:\n  system:\n    install:\n      - \"c\"\n",
	})
	_, err := load(t, dir, "spec.yaml", debianFacts)
	if err == nil || !strings.Contains(err.Error(), "include cycle: a.yaml -> b.yaml -> a.yaml") {
		t.Fatalf("cycle: %v", err)
	}
	s, err := load(t, dir, "d.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range s.Packages.System.Install {
		names = append(names, p.Name)
	}
	if strings.Join(names, ",") != "c,a,b" {
		t.Fatalf("diamond order: %v", names)
	}
}

func TestMergeRules(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml": `---
kind: "spec"
version: 1
include:
  - "base.yaml"
  - "extra.yaml"
vars:
  v: "spec"
packages:
  system:
    install:
      - name: "tf"
        version: "1.9.*"
    exclude:
      - "drop*"
users:
  - name: "u"
    groups:
      - "b"
dconf:
  /a:
    list:
      - "spec"
files:
  user:
    s.txt: "~/x"
`,
		"base.yaml": `---
kind: "layer"
version: 1
vars:
  v: "base"
  w: "${v}-w"
packages:
  system:
    install:
      - "git"
      - name: "tf"
        version: "1.8.*"
        hold: true
      - "dropme"
      - "git"
users:
  - name: "u"
    shell: "/bin/zsh"
    groups:
      - "a"
dconf:
  /a:
    list:
      - "base1"
      - "base2"
    other: true
files:
  user:
    b.txt: "~/x"
`,
		"extra.yaml": "---\nkind: \"layer\"\nversion: 1\nrepos:\n  copr:\n    - \"x/y\"\nsettings:\n  skip:\n    - \"dconf\"\n",
		"s.txt":      "s",
		"b.txt":      "b",
	})
	s, err := load(t, dir, "spec.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	inst := s.Packages.System.Install
	if len(inst) != 2 || inst[0].Name != "git" || inst[1].Name != "tf" || inst[1].Version != "1.9.*" {
		t.Fatalf("install: %+v", inst)
	}
	if len(s.Warnings) == 0 {
		t.Error("expected version override warning")
	}
	if s.Vars["v"] != "spec" {
		t.Errorf("vars precedence: %v", s.Vars)
	}
	u := s.Users[0]
	if u.Shell != "/bin/zsh" || len(u.Groups) != 2 {
		t.Errorf("users merge: %+v", u)
	}
	if l := s.Dconf["/a"]["list"]; len(l.Items) != 1 || l.Items[0].Value != "spec" {
		t.Errorf("dconf list must be replaced: %+v", l)
	}
	if s.Dconf["/a"]["other"] == nil {
		t.Error("dconf deep merge lost key")
	}
	if len(s.Files.User) != 1 {
		t.Errorf("spec must win the dest: %v", s.Files.User)
	}
}

func TestFileDestConflictInLayers(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml": "---\nkind: \"spec\"\nversion: 1\ninclude:\n  - \"a.yaml\"\n  - \"b.yaml\"\n",
		"a.yaml":    "---\nkind: \"layer\"\nversion: 1\nfiles:\n  user:\n    x: \"~/same\"\n",
		"b.yaml":    "---\nkind: \"layer\"\nversion: 1\nfiles:\n  user:\n    y: \"~/same\"\n",
	})
	_, err := load(t, dir, "spec.yaml", debianFacts)
	if err == nil || !strings.Contains(err.Error(), "two sources for ~/same") {
		t.Fatalf("got %v", err)
	}
	dir = writeFiles(t, map[string]string{
		"spec.yaml": "---\nkind: \"spec\"\nversion: 1\ninclude:\n  - \"a.yaml\"\n  - \"b.yaml\"\nfiles:\n  user:\n    z: \"~/same\"\n",
		"a.yaml":    "---\nkind: \"layer\"\nversion: 1\nfiles:\n  user:\n    x: \"~/same\"\n",
		"b.yaml":    "---\nkind: \"layer\"\nversion: 1\nfiles:\n  user:\n    y: \"~/same\"\n",
	})
	s, err := load(t, dir, "spec.yaml", debianFacts)
	if err != nil {
		t.Fatalf("the spec settles a dest two layers share: %v", err)
	}
	if _, ok := s.Files.User["z"]; !ok || len(s.Files.User) != 1 {
		t.Fatalf("files: %v", s.Files.User)
	}
}

func TestInterpolation(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml": "---\nkind: \"spec\"\nversion: 1\nvars:\n  a: \"x\"\nsystem:\n  hostname: \"$${a}-${a}-${env.EDITOR}-${facts.distro}\"\n",
		"bad.yaml":  "---\nkind: \"spec\"\nversion: 1\nsystem:\n  hostname: \"${nope}\"\n",
	})
	s, err := load(t, dir, "spec.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	if s.System.Hostname != "${a}-x-nvim-debian" {
		t.Errorf("got %q", s.System.Hostname)
	}
	if _, err := load(t, dir, "bad.yaml", debianFacts); err == nil || !strings.Contains(err.Error(), "unknown variable ${nope}") {
		t.Errorf("got %v", err)
	}
}

func TestSpecFact(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"macbook.yaml": specYAML("name: \"laptop\"\ninclude:\n  - \"l.yaml\"\nvars:\n  profile: \"${facts.spec}\"\n"),
		"l.yaml":       layerYAML("system:\n  hostname: \"${facts.spec}-${profile}\"\n"),
	})
	s, err := load(t, dir, "macbook.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	if s.System.Hostname != "macbook-macbook" || s.Cond.Facts.Spec != "macbook" {
		t.Errorf("hostname %q, facts.spec %q", s.System.Hostname, s.Cond.Facts.Spec)
	}
}

func TestWhen(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml": `---
kind: "spec"
version: 1
packages:
  system:
    install:
      - name: "a"
        when: { hostname: "!work-*" }
      - name: "b"
        when:
          distro:
            - "fedora"
            - "debian"
      - name: "c"
        when: { os: "darwin" }
      - name: "d"
        when: { wsl: true }
`,
	})
	s, err := load(t, dir, "spec.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range s.Packages.System.Install {
		names = append(names, p.Name)
	}
	if strings.Join(names, ",") != "a,b" {
		t.Fatalf("got %v", names)
	}
}

func TestValidateReportsAnsibleIssues(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"spec.yaml": `---
kind: "spec"
version: 1
include:
  - "brew.yaml"
packages:
  system:
    install:
      - "pass"
      - "fzf"
    remove:
      - "pass"
`,
		"brew.yaml": "---\nkind: \"layer\"\nversion: 1\npackages:\n  brew:\n    install:\n      - \"docker-ls\"\n      - \"fzf\"\n      - \"docker-ls\"\n",
		"dup.yaml":  "---\nkind: \"spec\"\nversion: 1\ndconf:\n  /org/gnome/mutter:\n    attach-modal-dialogs: true\n    attach-modal-dialogs: true\n",
		"oct.yaml":  "---\nkind: \"spec\"\nversion: 1\nfiles:\n  user:\n    a:\n      dest: \"~/a\"\n      mode: 0644\n",
		"sec.yaml":  "---\nkind: \"spec\"\nversion: 1\nsecrets:\n  tok: \"plain\"\nsystem:\n  hostname: \"${secret.tok}\"\n",
	})
	s, err := load(t, dir, "spec.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	is := Validate(s, debianFacts)
	all := ""
	for _, i := range is {
		all += i.String() + "\n"
	}
	for _, want := range []string{`"pass" is in both install and remove`, `"fzf" is installed by both`, `"docker-ls" is listed twice`} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	if _, err := load(t, dir, "dup.yaml", debianFacts); err == nil || !strings.Contains(err.Error(), `duplicate key "attach-modal-dialogs"`) {
		t.Errorf("dup: %v", err)
	}
	if _, err := load(t, dir, "oct.yaml", debianFacts); err == nil || !strings.Contains(err.Error(), "must be a quoted string") {
		t.Errorf("octal: %v", err)
	}
	s, err = load(t, dir, "sec.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	if is := Validate(s, debianFacts); !strings.Contains(is.Err().Error(), "system.hostname holds a sensitive value") {
		t.Errorf("sensitive: %v", is.Err())
	}
}

func specYAML(body string) string { return "---\nkind: \"spec\"\nversion: 1\n" + body }

func layerYAML(body string) string { return "---\nkind: \"layer\"\nversion: 1\n" + body }

func TestLoadErrors(t *testing.T) {
	cases := []struct {
		name, spec, want string
		extra            map[string]string
	}{
		{"negative version", "---\nkind: \"spec\"\nversion: -1\n", "version must be a positive integer", nil},
		{"match before includes", specYAML("match:\n  os: \"darwin\"\ninclude:\n  - \"missing.yaml\"\n"), "does not match", nil},
		{"full form without name", specYAML("packages:\n  system:\n    install:\n      - version: \"1.2\"\n"), "s.yaml:7: package item needs a name", nil},
		{"empty item", specYAML("packages:\n  system:\n    install:\n      - {}\n"), "package item needs a name", nil},
		{"dest twice in the spec", specYAML("files:\n  user:\n    a:\n      dest: \"~/x\"\n      content: \"a\"\n    b:\n      dest: \"~/x\"\n      content: \"b\"\n"), "two sources for ~/x", nil},
		{"unquoted mode", specYAML("files:\n  user:\n    a:\n      dest: \"~/a\"\n      mode: 644\n"), "mode must be a quoted string", nil},
		{"bad when pattern", specYAML("packages:\n  system:\n    install:\n      - name: \"a\"\n        when: { hostname: \"[\" }\n"), `when.hostname: bad pattern "["`, nil},
		{"state file by glob only", specYAML("include:\n  - \"x.state.yaml\"\n"), "is a state file", map[string]string{"x.state.yaml": "---\nkind: \"state\"\n"}},
		{"var cycle", specYAML("vars:\n  a: \"${b}\"\n  b: \"${a}\"\n"), "variable cycle: a -> b -> a", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := map[string]string{"s.yaml": c.spec}
			for k, v := range c.extra {
				files[k] = v
			}
			_, err := load(t, writeFiles(t, files), "s.yaml", debianFacts)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestLoadMergeAndInterpolation(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"s.yaml": specYAML(`include:
  - "l.yaml"
  - "l*.state.yaml"
vars:
  tool: "htop"
  lit: "$${x}"
  ref: "${lit}/${lit}"
settings:
  removal:
    protected:
      - "b"
system: { hostname: "${ref}" }
packages:
  system:
    exclude:
      - "htop"
`),
		"l.yaml": layerYAML(`include:
settings:
  removal:
    protected:
      - "a"
system: { hostname: "layer", timezone: "UTC" }
packages:
  system:
    install:
      - "${tool}"
      - "git"
`),
		"l.state.yaml": "---\nkind: \"state\"\n",
	})
	s, err := load(t, dir, "s.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	if s.System.Hostname != "${x}/${x}" || s.Vars["ref"] != "${x}/${x}" {
		t.Errorf("escape expanded twice: hostname %q, ref %q", s.System.Hostname, s.Vars["ref"])
	}
	if s.System.Timezone != "UTC" {
		t.Errorf("flow maps must deep-merge: %+v", s.System)
	}
	if inst := s.Packages.System.Install; len(inst) != 1 || inst[0].Name != "git" {
		t.Errorf("exclude must match interpolated names: %+v", inst)
	}
	if p := s.Tree.Lookup("settings", "removal", "protected"); len(p.Items) != 1 || p.Items[0].Value != "b" {
		t.Errorf("settings lists follow higher-precedence-wins like the effective config: %+v", p.Plain())
	}
}

// Each file keeps its own interpolated settings, which the config resolves layer by layer.
func TestFileSettingsInterpolated(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"s.yaml":   specYAML("include:\n  - \"l.yaml\"\nvars:\n  keep: \"gnome-core\"\nsettings:\n  skip:\n    - \"dconf\"\n  removal:\n    protected:\n      - \"${keep}\"\n"),
		"l.yaml":   layerYAML("settings:\n  skip:\n    - \"files\"\n  removal:\n    protected:\n      - \"${keep}-extra\"\n"),
		"bad.yaml": specYAML("settings:\n  removal:\n    protected:\n      - \"${nope}\"\n"),
	})
	s, err := load(t, dir, "s.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range s.Loaded {
		if p := f.Settings.Lookup("removal", "protected", "0"); p != nil {
			got[f.Loc.Display] = p.Value
		}
		if sk := f.Settings.Get("skip"); sk == nil || len(sk.Items) != 1 {
			t.Errorf("%s: skip %v", f.Loc.Display, sk.Plain())
		}
	}
	if got["s.yaml"] != "gnome-core" || got["l.yaml"] != "gnome-core-extra" {
		t.Fatalf("settings: %v", got)
	}
	if f := s.Loaded[0]; f.Tree.Lookup("settings", "removal", "protected", "0").Value != "${keep}-extra" {
		t.Fatal("the file tree was interpolated in place")
	}
	if _, err := load(t, dir, "bad.yaml", debianFacts); err == nil || !strings.Contains(err.Error(), "unknown variable ${nope}") {
		t.Fatalf("unknown variable in settings: %v", err)
	}
}

type fakeDecryptor struct {
	plain string
	err   error
}

func (d fakeDecryptor) Decrypt(string, []byte) ([]byte, error) { return []byte(d.plain), d.err }

func TestSopsSensitivity(t *testing.T) {
	sops := "sops:\n  mac: \"ENC[x]\"\n  version: \"3.10.2\"\n"
	enc := "hooks:\n  pre_apply:\n    - \"ENC[AES256_GCM,data:eA==,type:str]\"\nsecrets:\n  tok: \"ENC[AES256_GCM,data:eQ==,type:str]\"\n"
	plain := layerYAML("hooks:\n  pre_apply:\n    - \"echo hi\"\nsecrets:\n  tok: \"t\"\n")
	cases := []struct {
		name, layer string
		dec         Decryptor
		hookErr     bool
	}{
		{"no key", layerYAML(enc + sops), nil, true},
		{"encrypted_regex", layerYAML(enc + sops + "  encrypted_regex: \"^(pre_apply|tok)$\"\n"), fakeDecryptor{plain: plain}, true},
		{"encrypted_comment_regex", layerYAML(enc + sops + "  encrypted_comment_regex: \"sops:enc\"\n"), fakeDecryptor{plain: plain}, true},
		{"whole file", layerYAML(enc + sops), fakeDecryptor{plain: plain}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFiles(t, map[string]string{
				"s.yaml":           specYAML("include:\n  - \"secret.sops.yaml\"\n"),
				"secret.sops.yaml": c.layer,
			})
			s, err := Load(context.Background(), filepath.Join(dir, "s.yaml"), Options{Facts: debianFacts, Decryptor: c.dec})
			if err != nil {
				t.Fatal(err)
			}
			err = Validate(s, debianFacts).Err()
			if hookErr := err != nil && strings.Contains(err.Error(), "hooks.pre_apply.0 holds a sensitive value"); hookErr != c.hookErr || !c.hookErr && err != nil {
				t.Fatalf("got %v", err)
			}
			if !s.Tree.Lookup("secrets", "tok").Sensitive || len(s.PlaintextSecrets) != 0 {
				t.Fatalf("encrypted secret: sensitive %v, plaintext %v", s.Tree.Lookup("secrets", "tok").Sensitive, s.PlaintextSecrets)
			}
		})
	}
}

func TestPlaintextSecrets(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"s.yaml": specYAML("include:\n  - \"l.yaml\"\nsecrets:\n  b: \"plain\"\n"),
		"l.yaml": layerYAML("secrets:\n  a: \"plain\"\n  b: \"overridden\"\n"),
	})
	s, err := load(t, dir, "s.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	is := CheckEncrypted(s)
	if len(is) != 2 || is[0].String() != `error: l.yaml:5: secrets.a is plaintext; encrypt it with "msw secret encrypt" or set secrets.require_encrypted: false` || is[1].Pos.Line != 7 {
		t.Fatalf("got %v", is)
	}
}

// A higher-precedence "secrets:" with no entries leaves the layer's plaintext secret in use and reported, without a position.
func TestPlaintextSecretUnderEmptySection(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"s.yaml": specYAML("include:\n  - \"l.yaml\"\nsecrets:\nsystem:\n  hostname: \"h\"\n"),
		"l.yaml": layerYAML("secrets:\n  tok: \"plain\"\nfiles:\n  user:\n    n:\n      dest: \"~/n\"\n      content: \"${secret.tok}\"\n"),
	})
	s, err := load(t, dir, "s.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	if is := CheckEncrypted(s); len(is) != 1 || !strings.Contains(is[0].Msg, "secrets.tok is plaintext") {
		t.Fatalf("got %v", is)
	}
}

// Lists merge on interpolated names: a layer's "${terminal}" and the spec's "alacritty" are one package.
func TestMergeOnResolvedNames(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"s.yaml": specYAML(`include:
  - "l.yaml"
vars:
  terminal: "alacritty"
  me: "tester"
packages:
  system:
    install:
      - name: "alacritty"
        version: "0.15*"
      - "git"
    remove:
      - "${editor}"
users:
  - name: "tester"
    groups:
      - "docker"
files:
  user:
    b.txt: "~/.config/alacritty/a.toml"
`),
		"l.yaml": layerYAML(`vars:
  terminal: "kitty"
  editor: "nano"
packages:
  system:
    install:
      - name: "${terminal}"
        version: "0.14*"
      - "${editor}"
users:
  - name: "${me}"
    shell: "/bin/zsh"
files:
  user:
    a.txt: "~/.config/${terminal}/a.toml"
`),
		"a.txt": "a",
		"b.txt": "b",
	})
	s, err := load(t, dir, "s.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range s.Packages.System.Install {
		names = append(names, p.Name+"@"+p.Version)
	}
	if got := strings.Join(names, ","); got != "alacritty@0.15*,nano@,git@" {
		t.Errorf("install: %s", got)
	}
	if !strings.Contains(strings.Join(s.Warnings, "\n"), `alacritty version "0.15*" overrides "0.14*" from l.yaml:10`) {
		t.Errorf("warnings: %v", s.Warnings)
	}
	if len(s.Users) != 1 || s.Users[0].Shell != "/bin/zsh" || len(s.Users[0].Groups) != 1 {
		t.Errorf("users: %+v", s.Users)
	}
	if _, ok := s.Files.User["b.txt"]; !ok || len(s.Files.User) != 1 {
		t.Errorf("the spec must win the resolved dest: %v", s.Files.User)
	}
	if err := Validate(s, debianFacts).Err(); err == nil || !strings.Contains(err.Error(), `"nano" is in both install and remove`) {
		t.Errorf("install/remove conflict: %v", err)
	}
}

func TestValidateIssues(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"module selector", "requires:\n  services:\n    - \"packages.system:x\"\n", ""},
		{"bad selector", "requires:\n  \"Bad\":\n    - \"packages.system:x\"\n", `error: s.yaml:5: requires: "Bad" is not a selector`},
		{"nameless user", "users:\n  - shell: \"/bin/zsh\"\n", "error: s.yaml:5: users: an entry has no name"},
		{"http source", "packages:\n  system:\n    install:\n      - name: \"x\"\n        source: \"http://e/x.deb\"\n", "error: s.yaml:7: packages.system: x: source must be an https URL"},
		{"copr position", "repos:\n  copr:\n    - \"nope\"\n", `error: s.yaml:6: repos.copr: "nope" must be owner/project`},
		{"plaintext auth", "repos:\n  apt:\n    x:\n      uris: \"https://e\"\n      suites: \"s\"\n      auth:\n        password: \"hunter2\"\n", "warning: s.yaml:10: repos.apt.x.auth.password looks like a secret"},
		{"plaintext var", "vars:\n  api_token: \"abc\"\n", "warning: s.yaml:5: vars.api_token looks like a secret"},
		{"secret-like source path", "files:\n  user:\n    secret.txt: \"~/s\"\n", ""},
		{"other user's home", "files:\n  user:\n    a:\n      dest: \"~other/a\"\n      content: \"x\"\n", "dest must start with ~/ or /"},
		{"dconf dir position", "dconf:\n  org/x:\n    k: 1\n", `error: s.yaml:5: dconf: "org/x" must be an absolute dir`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFiles(t, map[string]string{"s.yaml": specYAML(c.body), "secret.txt": "x"})
			s, err := load(t, dir, "s.yaml", debianFacts)
			if err != nil {
				t.Fatal(err)
			}
			all := ""
			for _, i := range Validate(s, debianFacts) {
				all += i.String() + "\n"
			}
			if c.want == "" && all != "" || !strings.Contains(all, c.want) {
				t.Fatalf("want %q, got:\n%s", c.want, all)
			}
		})
	}
}

func TestValidateOrderIsStable(t *testing.T) {
	dir := writeFiles(t, map[string]string{"s.yaml": specYAML("dconf:\n  b:\n    k: 1\n  a:\n    k: 1\n  c:\n    k: 1\n")})
	s, err := load(t, dir, "s.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, i := range Validate(s, debianFacts) {
		dirs = append(dirs, strings.Fields(i.Msg)[1])
	}
	if got := strings.Join(dirs, ","); got != `"a","b","c"` {
		t.Fatalf("issues not sorted: %s", got)
	}
}

// A layer can carry apt and dnf variants of a repo; only the active backend's variant must be complete.
func TestMixedRepoBackends(t *testing.T) {
	body := "repos:\n  apt:\n    hashicorp:\n      uris: \"https://apt.releases.hashicorp.com\"\n      suites: \"${facts.codename}\"\n      components: \"main\"\n" +
		"  dnf:\n    hashicorp:\n      baseurl: \"https://rpm.releases.hashicorp.com/fedora/$releasever/$basearch/stable\"\n" +
		"packages:\n  system:\n    install:\n      - name: \"terraform\"\n        repo: \"hashicorp\"\n"
	dir := writeFiles(t, map[string]string{"s.yaml": specYAML(body)})
	fedora := facts.Facts{OS: "linux", Distro: "fedora", Version: "42", Arch: "amd64", User: "tester", Home: "/home/tester", SystemPM: "dnf5"}
	mac := facts.Facts{OS: "darwin", Arch: "arm64", User: "tester", Home: "/Users/tester"}
	for name, f := range map[string]facts.Facts{"debian": debianFacts, "fedora": fedora, "macos": mac} {
		s, err := load(t, dir, "s.yaml", f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := Validate(s, f).Err(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	s, err := load(t, dir, "s.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	r := s.Repos.Apt["hashicorp"]
	r.Suites = ""
	s.Repos.Apt["hashicorp"] = r
	if err := Validate(s, debianFacts).Err(); err == nil || !strings.Contains(err.Error(), "repos.apt.hashicorp: set uris and suites") {
		t.Fatalf("incomplete active repo: %v", err)
	}
}

func TestPackageNamesAreNotOptions(t *testing.T) {
	dir := writeFiles(t, map[string]string{"spec.yaml": "---\nkind: \"spec\"\nversion: 1\npackages:\n  system:\n    install:\n      - \"--allow-downgrades\"\n    remove:\n      - \"-y\"\n"})
	s, err := load(t, dir, "spec.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	is := Validate(s, debianFacts)
	if n := strings.Count(is.Err().Error(), "is not a package name"); n != 2 {
		t.Fatalf("issues: %v", is)
	}
}

func TestValidateDnfTransactionOptions(t *testing.T) {
	fedora := facts.Facts{OS: "linux", Distro: "fedora", Version: "45", Arch: "x86_64", User: "tester", Home: "/home/tester", SystemPM: "dnf5"}
	release := "repos:\n  release:\n    rpmfusion-free:\n      package: \"rpmfusion-free-release\"\n      url: \"https://mirrors.rpmfusion.org/free/fedora/rpmfusion-free-release-${facts.version}.noarch.rpm\"\n      key_fingerprint: \"E9A4 91A3 DE24 7814 E7E0 67EA E06F 8ECD D651 FF2E\"\n"
	cases := []struct {
		name string
		f    facts.Facts
		body string
		want string
	}{
		{"target yaml", fedora, release + "packages:\n  system:\n    install:\n      - name: \"ffmpeg\"\n        replaces: [\"ffmpeg-free\", \"lib*-free\"]\n        requires: [\"repos.release:rpmfusion-free\"]\n      - name: \"@multimedia\"\n        weak_deps: false\n        exclude_packages: [\"PackageKit-gstreamer-plugin\"]\n", ""},
		{"installed and replaced", fedora, "packages:\n  system:\n    install:\n      - name: \"ffmpeg\"\n        replaces: [\"lib*-free\"]\n      - \"libavcodec-free\"\n", "libavcodec-free is in install and also replaced by ffmpeg"},
		{"circular", fedora, "packages:\n  system:\n    install:\n      - name: \"a\"\n        replaces: [\"b\"]\n      - name: \"b\"\n        replaces: [\"a\"]\n", "circular replacement: a and b replace each other"},
		{"group", fedora, "packages:\n  system:\n    install:\n      - name: \"@multimedia\"\n        replaces: [\"x\"]\n", "replaces is not supported on a group"},
		{"self", fedora, "packages:\n  system:\n    install:\n      - name: \"ffmpeg\"\n        replaces: [\"ff*\"]\n", `replaces entry "ff*" matches the package itself`},
		{"apt", debianFacts, "packages:\n  system:\n    install:\n      - name: \"ffmpeg\"\n        replaces: [\"ffmpeg-free\"]\n", "ffmpeg: replaces is dnf-only; skip the item on apt with when:"},
		{"apt skipped by when", debianFacts, "packages:\n  system:\n    install:\n      - name: \"ffmpeg\"\n        replaces: [\"ffmpeg-free\"]\n        when: { distro: \"fedora\" }\n", ""},
		{"brew", fedora, "packages:\n  brew:\n    install:\n      - name: \"x\"\n        weak_deps: false\n", "packages.brew: x: weak_deps is only supported in packages.system on dnf"},
		{"release on apt is skipped", debianFacts, release, ""},
		{"release without fingerprint", fedora, "repos:\n  release:\n    x:\n      package: \"x-release\"\n      url: \"https://e/x.rpm\"\n", "repos.release.x: key_fingerprint is required"},
		{"release bad fingerprint", fedora, "repos:\n  release:\n    x:\n      package: \"x-release\"\n      url: \"https://e/x.rpm\"\n      key_fingerprint: \"D651FF2E\"\n", "key_fingerprint must be 40 or 64 hex digits"},
		{"release http", fedora, "repos:\n  release:\n    x:\n      package: \"x-release\"\n      url: \"http://e/x.rpm\"\n      key_fingerprint: \"E9A491A3DE247814E7E067EAE06F8ECDD651FF2E\"\n", "repos.release.x: url must use https"},
		{"release package also installed", fedora, release + "packages:\n  system:\n    install:\n      - \"rpmfusion-free-release\"\n", "rpmfusion-free-release is managed by repos.release.rpmfusion-free"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFiles(t, map[string]string{"s.yaml": specYAML(c.body)})
			s, err := load(t, dir, "s.yaml", c.f)
			if err != nil {
				t.Fatal(err)
			}
			all := ""
			for _, i := range Validate(s, c.f) {
				if i.Level == Error {
					all += i.String() + "\n"
				}
			}
			if c.want == "" && all != "" || !strings.Contains(all, c.want) {
				t.Fatalf("want %q, got:\n%s", c.want, all)
			}
		})
	}
}

func TestReleaseURLInterpolatesFacts(t *testing.T) {
	fedora := facts.Facts{OS: "linux", Distro: "fedora", Version: "45", Arch: "x86_64", User: "tester", Home: "/home/tester", SystemPM: "dnf5"}
	dir := writeFiles(t, map[string]string{"s.yaml": specYAML("repos:\n  release:\n    rf:\n      package: \"rpmfusion-free-release\"\n      url: \"https://mirrors.rpmfusion.org/free/fedora/rpmfusion-free-release-${facts.version}.noarch.rpm\"\n      key_fingerprint: \"E9A491A3DE247814E7E067EAE06F8ECDD651FF2E\"\n      when: { distro: \"fedora\" }\n")})
	s, err := load(t, dir, "s.yaml", fedora)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Repos.Release["rf"].URL; got != "https://mirrors.rpmfusion.org/free/fedora/rpmfusion-free-release-45.noarch.rpm" {
		t.Fatalf("url: %s", got)
	}
	s, err = load(t, dir, "s.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Repos.Release) != 0 {
		t.Fatalf("when not applied: %v", s.Repos.Release)
	}
}

func TestExampleFedora(t *testing.T) {
	dir, _ := filepath.Abs("../../examples/workstation")
	fedora := facts.Facts{OS: "linux", Distro: "fedora", Version: "45", Arch: "amd64", Desktop: "gnome", Hostname: "fedora", User: "tester", Home: "/home/tester", SystemPM: "dnf5"}
	s, err := load(t, dir, "fedora.yaml", fedora)
	if err != nil {
		t.Fatal(err)
	}
	if is := Validate(s, fedora); is.HasErrors() {
		t.Fatal(is.Err())
	}
	if got := s.Repos.Release["rpmfusion-free"].URL; !strings.HasSuffix(got, "rpmfusion-free-release-45.noarch.rpm") {
		t.Fatalf("release url: %s", got)
	}
}

func TestFileSourceEnv(t *testing.T) {
	dotfiles := writeFiles(t, map[string]string{"zshrc": "x", "nvim/init.lua": "y"})
	dir := writeFiles(t, map[string]string{"s.yaml": "---\nkind: \"spec\"\nversion: 1\nfiles:\n  user:\n    $DOTS/zshrc: \"~/.zshrc\"\n    ${env.DOTS}/nvim/: \"~/.config/nvim/\"\n"})
	env := func(k string) (string, bool) {
		if k == "DOTS" {
			return dotfiles, true
		}
		return "", false
	}
	s, err := Load(context.Background(), filepath.Join(dir, "s.yaml"), Options{Facts: debianFacts, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := s.Files.User[filepath.Join(dotfiles, "zshrc")]; !ok || e.Src.Path != filepath.Join(dotfiles, "zshrc") {
		t.Errorf("$DOTS source: %+v", s.Files.User)
	}
	if e, ok := s.Files.User[filepath.Join(dotfiles, "nvim")+"/"]; !ok || e.Src.Path != filepath.Join(dotfiles, "nvim") {
		t.Errorf("${env.DOTS} directory source: %+v", s.Files.User)
	}
	if is := Validate(s, debianFacts); is.HasErrors() {
		t.Fatal(is.Err())
	}

	for src, want := range map[string]string{
		"$MISSING/x":        "environment variable MISSING is not set",
		"${env.MISSING}/x":  "environment variable MISSING is not set",
		"${env.}/x":         "empty ${env.}",
		"$DOTS/a$$b/c":      "",
		"$DOTS/a$-b/$1":     "",
		"files/${name}/${x": "",
	} {
		got, err := expandEnv(src, env)
		switch {
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("expandEnv(%q) = %q, %v; want error %q", src, got, err, want)
		case want == "" && err != nil:
			t.Errorf("expandEnv(%q): %v", src, err)
		}
	}
	if got, _ := expandEnv("$DOTS/a$$b/$-c", env); got != dotfiles+"/a$b/$-c" {
		t.Errorf("escapes: %q", got)
	}
	if got, _ := expandEnv("files/${name}/${DOTS}/${x", env); got != "files/${name}/${DOTS}/${x" {
		t.Errorf("other ${...} is literal: %q", got)
	}
}

func TestBlocksAndSpecCondition(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"mbpmacos.yaml": specYAML(`name: "laptop"
include:
  - "layers/base.yaml"
  - path: "layers/work.yaml"
    when: { spec: "!mbp*" }
packages:
  brew:
    install:
      - "git"
`),
		"layers/work.yaml": layerYAML(`packages:
  brew:
    install:
      - "slack"
`),
		"layers/base.yaml": layerYAML(`packages:
  brew:
    install:
      - "jq"
      - name: "only-laptop"
        when: { spec: "laptop" }
      - name: "only-other"
        when: { spec: "other.yaml" }
files:
  user:
    zshrc: "~/.zshrc"
blocks:
  - when: { spec: "mbpmacos.yaml", os: "linux" }
    packages:
      brew:
        install:
          - "pass"
          - name: "jq"
            hold: true
          - { debian: "deb-only", fedora: "fed-only" }
    files:
      user:
        zshrc-mac: "~/.zshrc"
    vars:
      editor: "vim"
  - when: { spec: "mbpmacos" }
    packages:
      brew:
        install:
          - name: "linux-only"
            when: { os: "darwin" }
  - when: { spec: "other.yaml" }
    packages:
      brew:
        install:
          - "skipped"
    services:
      bogus: {}
`),
	})
	s, err := load(t, dir, "mbpmacos.yaml", debianFacts)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range s.Packages.Brew.Install {
		names = append(names, p.Name)
		if p.Name == "jq" && !p.Hold {
			t.Error("block item did not override the file body's item")
		}
	}
	if got := strings.Join(names, ","); got != "jq,only-laptop,pass,deb-only,git" {
		t.Fatalf("install: %s", got)
	}
	if len(s.Files.User) != 1 || s.Files.User["layers/zshrc-mac"].Dest != "~/.zshrc" {
		t.Fatalf("block file entry must replace the body's entry for its dest: %v", s.Files.User)
	}
	if s.Vars["editor"] != "vim" {
		t.Errorf("block vars: %v", s.Vars)
	}
	if len(s.Services) != 0 {
		t.Errorf("inactive block applied: %v", s.Services)
	}
	for _, w := range s.Warnings {
		if strings.Contains(w, "listed twice") {
			t.Errorf("block override warned: %s", w)
		}
	}
	if slices := s.Cond.Spec; strings.Join(slices, ",") != "laptop,mbpmacos,mbpmacos.yaml" {
		t.Errorf("spec names: %v", slices)
	}
}

func TestBlockErrors(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"no when":       {"blocks:\n  - packages: {}\n", "expected a map with when"},
		"bad key":       {"blocks:\n  - when: { os: \"linux\" }\n    include: []\n", `"include" is not allowed in a block`},
		"not a list":    {"blocks: {}\n", "blocks: expected a list"},
		"bad condition": {"blocks:\n  - when: { planet: \"mars\" }\n", `unknown condition "planet"`},
	} {
		t.Run(name, func(t *testing.T) {
			dir := writeFiles(t, map[string]string{"spec.yaml": specYAML(tc.body)})
			if _, err := load(t, dir, "spec.yaml", debianFacts); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
	dir := writeFiles(t, map[string]string{"spec.yaml": specYAML("match:\n  spec: \"spec.yaml\"\n")})
	if _, err := load(t, dir, "spec.yaml", debianFacts); err == nil || !strings.Contains(err.Error(), "spec: not allowed in match") {
		t.Fatalf("spec in match: %v", err)
	}
}

func TestSopsSensitivityInBlocks(t *testing.T) {
	sops := "sops:\n  mac: \"ENC[x]\"\n  version: \"3.10.2\"\n"
	enc := "blocks:\n  - when: \"ENC[AES256_GCM,data:eA==,type:str]\"\n    secrets:\n      tok: \"ENC[AES256_GCM,data:eQ==,type:str]\"\n    files:\n      user:\n        f: \"ENC[AES256_GCM,data:eQ==,type:str]\"\n"
	plain := layerYAML("blocks:\n  - when: { os: \"linux\" }\n    secrets:\n      tok: \"t\"\n    files:\n      user:\n        f:\n          dest: \"~/.f\"\n          content: \"c\"\n")
	enc = strings.Replace(enc, "        f: \"ENC[AES256_GCM,data:eQ==,type:str]\"\n", "        f:\n          dest: \"ENC[AES256_GCM,data:eQ==,type:str]\"\n          content: \"ENC[AES256_GCM,data:eQ==,type:str]\"\n", 1)
	dir := writeFiles(t, map[string]string{
		"s.yaml":           specYAML("include:\n  - \"secret.sops.yaml\"\n"),
		"secret.sops.yaml": layerYAML(enc + sops),
	})
	s, err := Load(context.Background(), filepath.Join(dir, "s.yaml"), Options{Facts: debianFacts, Decryptor: fakeDecryptor{plain: plain}})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.PlaintextSecrets) != 0 {
		t.Errorf("block secret counted as plaintext: %v", s.PlaintextSecrets)
	}
	if e := s.Files.User["f"]; !e.Sensitive || e.Dest != "~/.f" {
		t.Errorf("block file content must stay sensitive: %+v", e)
	}
}
