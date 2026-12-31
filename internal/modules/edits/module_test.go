package edits_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/modules"
	"msw/internal/modules/edits"
	"msw/internal/modules/modtest"
	"msw/internal/resource"
)

func harness(t *testing.T) *modtest.Harness {
	return modtest.New(t, func() []modules.Module { return []modules.Module{edits.New()} })
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const dnf = `# dnf config
[main]
gpgcheck=True
installonly_limit=3
`

func TestINIAdoptSetDriftRestore(t *testing.T) {
	h := harness(t)
	p := modtest.WriteFile(t, h.HomePath(".config/dnf.conf"), dnf)
	h.Spec("edits:\n  ~/.config/dnf.conf:\n    format: \"ini\"\n    set:\n      main:\n        gpgcheck: \"True\"\n        max_parallel_downloads: 10\n        installonly_limit: 5\n")
	plan := h.Apply()
	if c := modtest.Change(t, plan, "edits:~/.config/dnf.conf#/main/gpgcheck"); c.Action != resource.Adopt {
		t.Fatalf("equal key adopts: %+v", c)
	}
	if c := modtest.Change(t, plan, "edits:~/.config/dnf.conf#/main/max_parallel_downloads"); c.Action != resource.Create || c.Detail != "(absent) -> 10" {
		t.Fatalf("new key: %+v", c)
	}
	if c := modtest.Change(t, plan, "edits:~/.config/dnf.conf#/main/installonly_limit"); c.Action != resource.Update || c.Detail != "3 -> 5" {
		t.Fatalf("changed key: %+v", c)
	}
	want := "# dnf config\n[main]\ngpgcheck=True\ninstallonly_limit=5\nmax_parallel_downloads=10\n"
	if got := read(t, p); got != want {
		t.Fatalf("file:\n%s", got)
	}
	if s := modtest.Summary(h.Apply()); s != "" {
		t.Fatalf("re-apply:\n%s", s)
	}
	modtest.WriteFile(t, p, strings.Replace(want, "limit=5", "limit=7", 1))
	c := modtest.Change(t, h.Plan(), "edits:~/.config/dnf.conf#/main/installonly_limit")
	if c.Action != resource.Update || !c.Drift {
		t.Fatalf("drift: %+v", c)
	}
	h.Apply()
	h.Spec("")
	plan = h.Apply()
	if c := modtest.Change(t, plan, "edits:~/.config/dnf.conf#/main/gpgcheck"); c.Action != resource.Forget {
		t.Fatalf("adopted unchanged key is forgotten: %+v", c)
	}
	if c := modtest.Change(t, plan, "edits:~/.config/dnf.conf#/main/installonly_limit"); c.Label != "restore" {
		t.Fatalf("restore: %+v", c)
	}
	if got := read(t, p); got != dnf {
		t.Fatalf("removal must restore the original file:\n%s", got)
	}
}

func TestUserEditLeftAloneOnRemoval(t *testing.T) {
	h := harness(t)
	p := modtest.WriteFile(t, h.HomePath("x.conf"), "a=1\n")
	h.Spec("edits:\n  ~/x.conf:\n    format: \"kv\"\n    set:\n      a: \"2\"\n")
	h.Apply()
	modtest.WriteFile(t, p, "a=3\n")
	h.Spec("")
	if c := modtest.Change(t, h.Apply(), "edits:~/x.conf#/a"); c.Action != resource.Forget || !strings.Contains(c.Detail, "changed outside msw") {
		t.Fatalf("user edit: %+v", c)
	}
	if read(t, p) != "a=3\n" {
		t.Fatal("user edit overwritten")
	}
}

func TestJSONCAndTOMLAndUnset(t *testing.T) {
	h := harness(t)
	settings := modtest.WriteFile(t, h.HomePath(".config/Code/User/settings.json"), "{\n  // font\n  \"editor.fontSize\": 12,\n  \"old\": true,\n}\n")
	starship := modtest.WriteFile(t, h.HomePath(".config/starship.toml"), "add_newline = false\n")
	h.Spec(`edits:
  ~/.config/Code/User/settings.json:
    set:
      editor.fontSize: 14
      "[go]":
        editor.formatOnSave: true
    unset:
      - "old"
  ~/.config/starship.toml:
    set:
      character:
        success_symbol: "[>](bold green)"
`)
	h.Apply()
	if got := read(t, settings); got != "{\n  // font\n  \"editor.fontSize\": 14,\n  \"[go]\": {\n    \"editor.formatOnSave\": true\n  },\n}\n" {
		t.Fatalf("settings.json:\n%s", got)
	}
	if got := read(t, starship); got != "add_newline = false\n\n[character]\nsuccess_symbol = \"[>](bold green)\"\n" {
		t.Fatalf("starship.toml:\n%s", got)
	}
	if s := modtest.Summary(h.Apply()); s != "" {
		t.Fatalf("re-apply:\n%s", s)
	}
	h.Spec("")
	h.Apply()
	if got := read(t, settings); !strings.Contains(got, "\"old\": true") || !strings.Contains(got, "\"editor.fontSize\": 12") || strings.Contains(got, "[go]") {
		t.Fatalf("removal must restore the unset key and the old value:\n%s", got)
	}
	if got := read(t, starship); got != "add_newline = false\n" {
		t.Fatalf("starship.toml after removal:\n%s", got)
	}
}

func TestBlocksLinesAndCreate(t *testing.T) {
	h := harness(t)
	rc := modtest.WriteFile(t, h.HomePath(".bashrc"), "export EDITOR=nano\nalias ll='ls -l'\n")
	h.Spec(`edits:
  ~/.bashrc:
    blocks:
      starship: |
        eval "$(starship init bash)"
    lines:
      - "set -o vi"
      - line: "export EDITOR=vim"
        match: "^export EDITOR="
  ~/.config/new/app.conf:
    format: "kv"
    set:
      key: "v"
    on_change: "app reload"
`)
	plan := h.Apply()
	want := "export EDITOR=vim\nalias ll='ls -l'\n# BEGIN msw starship\neval \"$(starship init bash)\"\n# END msw starship\nset -o vi\n"
	if got := read(t, rc); got != want {
		t.Fatalf(".bashrc:\n%s", got)
	}
	if c := modtest.Change(t, plan, "edits:~/.bashrc#match:^export EDITOR="); c.Label != "replace line" {
		t.Fatalf("match line: %+v", c)
	}
	created := h.HomePath(".config/new/app.conf")
	if read(t, created) != "key=v\n" {
		t.Fatal("file not created")
	}
	if fi, _ := os.Stat(created); fi.Mode().Perm() != 0o644 {
		t.Fatalf("created mode %v", fi.Mode())
	}
	var reload bool
	for _, c := range h.Fake.Calls {
		reload = reload || strings.Contains(c.String(), "app reload")
	}
	if !reload {
		t.Fatal("on_change not queued")
	}
	h.Spec(`edits:
  ~/.bashrc:
    lines:
      - line: "export EDITOR=hx"
        match: "^export EDITOR="
`)
	h.Apply()
	if got := read(t, rc); got != "export EDITOR=hx\nalias ll='ls -l'\n" {
		t.Fatalf("after removing block and line:\n%s", got)
	}
	h.Spec("")
	h.Apply()
	if got := read(t, rc); got != "export EDITOR=nano\nalias ll='ls -l'\n" {
		t.Fatalf("a match line restores the original line:\n%s", got)
	}
}

func TestOneWritePerFile(t *testing.T) {
	h := harness(t)
	p := modtest.WriteFile(t, h.HomePath("k.conf"), "")
	h.Spec("edits:\n  ~/k.conf:\n    format: \"kv\"\n    set:\n      a: \"1\"\n      b: \"2\"\n      c: \"3\"\n")
	dir := filepath.Dir(p)
	before, _ := os.ReadDir(dir)
	h.Apply()
	after, _ := os.ReadDir(dir)
	if len(before) != len(after) || read(t, p) != "a=1\nb=2\nc=3\n" {
		t.Fatalf("file: %q", read(t, p))
	}
}

func TestSymlinks(t *testing.T) {
	h := harness(t)
	target := modtest.WriteFile(t, h.HomePath("dotfiles/gitconfig"), "[user]\nname = a\n")
	link := h.HomePath(".gitconfig")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	h.Spec("edits:\n  ~/.gitconfig:\n    format: \"ini\"\n    set:\n      user:\n        name: \"b\"\n")
	h.Apply()
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink replaced by a file")
	}
	if read(t, target) != "[user]\nname = b\n" {
		t.Fatalf("target: %s", read(t, target))
	}

	h.Facts.Home = h.HomePath("") + "/nothome"
	h.Spec("edits:\n  " + link + ":\n    format: \"ini\"\n    set:\n      user:\n        name: \"c\"\n")
	if c := modtest.Change(t, h.Plan(), "edits:"+link+"#/user/name"); !strings.Contains(c.Blocked, "is a symlink") {
		t.Fatalf("system symlink: %+v", c)
	}
}

func TestSystemScopeAndMode(t *testing.T) {
	h := harness(t)
	p := modtest.WriteFile(t, filepath.Join(t.TempDir(), "etc", "logind.conf"), "[Login]\n#HandleLidSwitch=suspend\n")
	h.Spec("edits:\n  " + p + ":\n    format: \"ini\"\n    mode: \"0640\"\n    set:\n      Login:\n        HandleLidSwitch: \"ignore\"\n    on_change: \"systemctl kill -s HUP systemd-logind\"\n")
	plan := h.Plan()
	c := modtest.Change(t, plan, "edits:"+p+"#/Login/HandleLidSwitch")
	if c.Desired.Attrs.String("scope") != "system" {
		t.Fatalf("scope: %v", c.Desired.Attrs)
	}
	if c := modtest.Change(t, plan, "edits:"+p+"#mode"); c.Label != "chmod" {
		t.Fatalf("mode: %+v", c)
	}
	h.Apply()
	var install, hup bool
	for _, call := range h.Fake.Calls {
		s := call.String()
		install = install || call.Sudo && strings.Contains(s, "install") && strings.Contains(s, "-m 0640") && strings.HasSuffix(s, p)
		hup = hup || call.Sudo && strings.Contains(s, "systemd-logind")
	}
	if !install || !hup {
		t.Fatalf("sudo install with mode and handler: %v", h.Fake.Calls)
	}
}

func TestSensitiveEdits(t *testing.T) {
	h := harness(t)
	npmrc := modtest.WriteFile(t, h.HomePath(".npmrc"), "//registry.npmjs.org/:_authToken=oldtoken\ncolor=true\n")
	if err := os.Chmod(npmrc, 0o644); err != nil {
		t.Fatal(err)
	}
	spec := func(tok string) {
		h.Spec("secrets:\n  npm: \"" + tok + "\"\nedits:\n  ~/.npmrc:\n    format: \"kv\"\n    set:\n      \"//registry.npmjs.org/:_authToken\": \"${secret.npm}\"\n  ~/.pypirc:\n    format: \"ini\"\n    set:\n      pypi:\n        password: \"${secret.npm}\"\n")
	}
	spec("newtoken")
	plan := h.Apply()
	addr := "edits:~/.npmrc#/~1~1registry.npmjs.org~1:_authToken"
	c := modtest.Change(t, plan, addr)
	if !c.Sensitive || strings.Contains(c.Detail, "token") {
		t.Fatalf("plan shows the secret: %+v", c)
	}
	if !strings.Contains(read(t, npmrc), "_authToken=newtoken") {
		t.Fatal("secret not written")
	}
	notices := strings.Join(h.Last.Notices(), "\n")
	if !strings.Contains(notices, "world-readable") {
		t.Fatalf("world-readable notice: %q", notices)
	}
	if fi, _ := os.Stat(h.HomePath(".pypirc")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("a file created for a secret is 0600: %v", fi.Mode())
	}
	raw, _ := os.ReadFile(h.Store.Path)
	if strings.Contains(string(raw), "token") {
		t.Fatalf("state holds a secret:\n%s", raw)
	}
	st := h.Attrs(addr)
	if st.String("hmac") == "" || st.String("previous_hmac") == "" || !st.Bool("previous_backup") {
		t.Fatalf("state: %v", st)
	}
	var backup string
	_ = filepath.WalkDir(h.StateDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			backup = p
		}
		return nil
	})
	if fi, err := os.Stat(backup); err != nil || fi.Mode().Perm() != 0o600 || read(t, backup) != "oldtoken" {
		t.Fatalf("previous value backup %s: %v", backup, err)
	}
	if !strings.Contains(strings.Join(h.Secrets.Added, ","), "oldtoken") {
		t.Fatal("previous secret not registered for redaction")
	}

	if s := modtest.Summary(h.Plan()); s != "" {
		t.Fatalf("re-plan:\n%s", s)
	}
	modtest.WriteFile(t, npmrc, "//registry.npmjs.org/:_authToken=tampered\ncolor=true\n")
	if c := modtest.Change(t, h.Plan(), addr); !c.Drift {
		t.Fatalf("drift by hmac: %+v", c)
	}
	h.Opts.ShowSensitive = true
	if c := modtest.Change(t, h.Plan(), addr); c.Detail != "tampered -> newtoken" {
		t.Fatalf("--show-sensitive: %q", c.Detail)
	}
	h.Opts.ShowSensitive = false
	h.Apply()
	h.Spec("")
	h.Apply()
	if got := read(t, npmrc); got != "//registry.npmjs.org/:_authToken=oldtoken\ncolor=true\n" {
		t.Fatalf("previous secret not restored:\n%s", got)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatal("backup left after restore")
	}
}

func TestUnknownSecretIsSkippedOrFails(t *testing.T) {
	h := harness(t)
	h.Spec("secrets:\n  tok:\n    pass: \"x/y\"\nedits:\n  ~/.npmrc:\n    format: \"kv\"\n    set:\n      token: \"${secret.tok}\"\n")
	if _, _, err := h.PlanErr(); err == nil || !strings.Contains(err.Error(), "decrypt") {
		t.Fatalf("unknown value must fail the plan: %v", err)
	}
	h.Opts.SkipSensitive = true
	if c := modtest.Change(t, h.Plan(), "edits:~/.npmrc#/token"); c.Action != resource.Noop {
		t.Fatalf("skip: %+v", c)
	}
	if _, err := os.Stat(h.HomePath(".npmrc")); !os.IsNotExist(err) {
		t.Fatal("placeholder written")
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	h := harness(t)
	p := modtest.WriteFile(t, h.HomePath("x.conf"), "a=1\n")
	h.Spec("edits:\n  ~/x.conf:\n    format: \"kv\"\n    set:\n      a: \"2\"\n")
	h.Opts.DryRun = true
	h.Apply()
	if read(t, p) != "a=1\n" {
		t.Fatal("dry run wrote the file")
	}
}

func TestPointer(t *testing.T) {
	if got := edits.Pointer([]string{"a/b", "c~d", "[go]"}); got != "/a~1b/c~0d/[go]" {
		t.Fatal(got)
	}
	if got := edits.UnsetPath("json", "a~1b/c"); len(got) != 2 || got[0] != "a/b" {
		t.Fatal(got)
	}
	if got := edits.UnsetPath("kv", "//x/y"); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestReplacedValuesStayOutOfState(t *testing.T) {
	h := harness(t)
	npmrc := modtest.WriteFile(t, h.HomePath(".npmrc"), "//r/:_authToken=handwritten-token\ncolor=true\nloglevel=warn\n")
	h.Spec("edits:\n  ~/.npmrc:\n    format: \"kv\"\n    unset:\n      - \"//r/:_authToken\"\n    set:\n      loglevel: \"info\"\n")
	p := h.Apply()
	unset := modtest.Change(t, p, "edits:~/.npmrc#/~1~1r~1:_authToken")
	if strings.Contains(unset.Detail, "handwritten") {
		t.Fatalf("plan shows the removed value: %q", unset.Detail)
	}
	if strings.Contains(read(t, npmrc), "_authToken") {
		t.Fatal("key not removed")
	}
	raw, _ := os.ReadFile(h.Store.Path)
	if strings.Contains(string(raw), "handwritten") {
		t.Fatalf("state holds the removed value:\n%s", raw)
	}
	if st := h.Attrs("edits:~/.npmrc#/loglevel"); st.String("previous") != "warn" {
		t.Fatalf("an ordinary previous value stays readable in state: %v", st)
	}
	h.Spec("")
	h.Apply()
	if got := read(t, npmrc); !strings.Contains(got, "//r/:_authToken=handwritten-token\n") || !strings.Contains(got, "loglevel=warn\n") {
		t.Fatalf("restore from the backup:\n%s", got)
	}
}

func TestPreviousValueKeptWhenEditTurnsSensitive(t *testing.T) {
	h := harness(t)
	conf := modtest.WriteFile(t, h.HomePath(".tool.conf"), "endpoint=original\n")
	h.Spec("edits:\n  ~/.tool.conf:\n    format: \"kv\"\n    set:\n      endpoint: \"plain\"\n")
	h.Apply()
	h.Spec("secrets:\n  ep: \"secret-endpoint\"\nedits:\n  ~/.tool.conf:\n    format: \"kv\"\n    set:\n      endpoint: \"${secret.ep}\"\n")
	h.Apply()
	if st := h.Attrs("edits:~/.tool.conf#/endpoint"); st.String("previous") != "" || !st.Bool("previous_backup") {
		t.Fatalf("previous value must move to the backup: %v", st)
	}
	h.Spec("")
	h.Apply()
	if got := read(t, conf); got != "endpoint=original\n" {
		t.Fatalf("original not restored:\n%s", got)
	}
}
