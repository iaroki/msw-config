package app

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/facts"
	"msw/internal/spec"
	"msw/internal/ytree"
)

func TestInteractive(t *testing.T) {
	t.Setenv("MSW_AUTO", "")
	notTTY := strings.NewReader("")
	var out bytes.Buffer
	for _, c := range []struct {
		setting, auto string
		yes, want     bool
	}{
		{"always", "", false, true},
		{"always", "", true, false},
		{"always", "1", false, false},
		{"always", "false", false, true},
		{"never", "", false, false},
		{"auto", "", false, false},
	} {
		t.Setenv("MSW_AUTO", c.auto)
		if got := interactive(config.Config{Interactive: c.setting}, Flags{AutoApprove: c.yes}, notTTY, &out); got != c.want {
			t.Errorf("interactive(%s, MSW_AUTO=%q, -y=%v) = %v", c.setting, c.auto, c.yes, got)
		}
	}
}

func TestSpecRef(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("MSW_SPEC", "")
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	c := config.Config{Repo: repo, Specs: map[string]string{"work": "hosts/work.yaml", "far": "https://example.com/x.yaml"}}
	for _, tc := range []struct {
		f    Flags
		env  string
		host string
		want string
	}{
		{Flags{Spec: "a.yaml"}, "b.yaml", "work", "a.yaml"},
		{Flags{}, "b.yaml", "work", "b.yaml"},
		{Flags{}, "", "work", filepath.Join(repo, "hosts/work.yaml")},
		{Flags{}, "", "far", "https://example.com/x.yaml"},
	} {
		t.Setenv("MSW_SPEC", tc.env)
		if got, err := specRef(tc.f, c, tc.host, nil); err != nil || got != tc.want {
			t.Errorf("specRef(%+v, MSW_SPEC=%q, %s) = %q, %v", tc.f, tc.env, tc.host, got, err)
		}
	}
	t.Setenv("MSW_SPEC", "")
	if _, err := specRef(Flags{}, c, "home", nil); err == nil || !strings.Contains(err.Error(), `no spec for host "home"`) {
		t.Fatalf("missing spec: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "home.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := specRef(Flags{}, c, "home", nil); err != nil || got != filepath.Join(repo, "home.yaml") {
		t.Fatalf("repo spec: %q, %v", got, err)
	}
}

func TestSpecRefMachines(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("MSW_SPEC", "")
	repo := filepath.Join(dir, "repo")
	write := func(rel, body string) {
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("msw.yaml", "---\nkind: \"config\"\nversion: 1\nmachines:\n  home:\n    hostname: \"www\"\n  work:\n    hostname: \"dukebook\"\n    spec: \"hosts/work.yaml\"\n  vault:\n    hostname: \"safe\"\n")
	write("home.yaml", "")
	write("www.yaml", "")
	write("vault.sops.yaml", "")
	c := config.Config{Repo: repo}
	for host, want := range map[string]string{"www": "home.yaml", "dukebook": "hosts/work.yaml", "safe": "vault.sops.yaml"} {
		if got, err := specRef(Flags{}, c, host, nil); err != nil || got != filepath.Join(repo, want) {
			t.Errorf("specRef(%s) = %q, %v", host, got, err)
		}
	}
	c.Specs = map[string]string{"www": "www.yaml"}
	if got, err := specRef(Flags{}, c, "www", nil); err != nil || got != filepath.Join(repo, "www.yaml") {
		t.Errorf("specs.<hostname> must win over machines: %q, %v", got, err)
	}
	if _, err := specRef(Flags{}, config.Config{Repo: repo}, "other", nil); err == nil || !strings.Contains(err.Error(), "machines in "+filepath.Join(repo, "msw.yaml")) {
		t.Errorf("tried list: %v", err)
	}
	t.Chdir(repo)
	if got, err := specRef(Flags{}, config.Config{}, "www", nil); err != nil || filepath.Base(got) != "home.yaml" {
		t.Errorf("msw.yaml of the working directory: %q, %v", got, err)
	}
	write("msw.yaml", "---\nkind: \"config\"\nversion: 1\nmachines:\n  a:\n    hostname: \"x\"\n  b:\n    hostname: \"x\"\n")
	if _, err := specRef(Flags{}, c, "x", nil); err == nil || !strings.Contains(err.Error(), "machines a, b all have hostname") {
		t.Errorf("duplicate hostname: %v", err)
	}
}

func TestCollectSkips(t *testing.T) {
	t.Setenv("MSW_SKIP", "packages.brew, packages.flatpak")
	tree := ytree.NewMap()
	settings := ytree.NewMap()
	settings.Set("skip", ytree.NewStrings("dconf"))
	tree.Set("settings", settings)
	s := &Session{
		Flags:  Flags{Skips: []string{"services,packages.brew", "services"}},
		Facts:  facts.Facts{Hostname: "box"},
		Spec:   &spec.Spec{Tree: tree},
		Config: &config.Resolved{Config: config.Config{Skip: map[string][]string{"box": {"files"}, "other": {"fonts"}}}},
	}
	if err := s.collectSkips(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, sk := range s.Skips {
		got = append(got, sk.Selector+" <- "+strings.Split(sk.Origin, " (")[0])
	}
	want := []string{"services <- flag -x", "packages.brew <- flag -x", "packages.flatpak <- env MSW_SKIP", "dconf <- settings.skip", "files <- user config skip.box"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || len(s.skipSels) != len(want) {
		t.Fatalf("skips:\n%s", strings.Join(got, "\n"))
	}
	s = &Session{Flags: Flags{Skips: []string{"packages:"}}, Spec: &spec.Spec{Tree: ytree.NewMap()}, Config: &config.Resolved{}}
	if err := s.collectSkips(); err == nil || !strings.Contains(err.Error(), "skip from flag -x") {
		t.Fatalf("bad selector: %v", err)
	}
}

func TestSpecHashMasksSecrets(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hash := func(secret, plain string) string {
		tree := ytree.NewMap()
		n := ytree.NewString(secret)
		n.Sensitive = true
		tree.Set("token", n)
		tree.Set("editor", ytree.NewString(plain))
		s := &Session{Spec: &spec.Spec{Tree: tree}, Hooks: &Hooks{secrets: &secretsImpl{}}}
		return s.SpecHash()
	}
	a := hash("s3cret", "vim")
	if a != hash("s3cret", "vim") {
		t.Fatal("hash not stable")
	}
	if a == hash("other", "vim") || a == hash("s3cret", "nano") {
		t.Fatal("hash ignores a change")
	}
}

func TestLogHandlerRedacts(t *testing.T) {
	var buf bytes.Buffer
	h := logHandler{
		handlers: []slog.Handler{slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})},
		redact:   func(s string) string { return strings.ReplaceAll(s, "hunter2", "(sensitive)") },
	}
	log := slog.New(h)
	log.Info("password hunter2", "arg", "x=hunter2")
	log.With("cmd", "echo hunter2").Info("run")
	log.WithGroup("sudo").Info("auth", "stdin", "hunter2")
	log.Debug("debug hunter2")
	got := buf.String()
	if strings.Contains(got, "hunter2") || strings.Count(got, "(sensitive)") != 5 || !strings.Contains(got, "sudo.stdin=(sensitive)") {
		t.Fatalf("log:\n%s", got)
	}
}
