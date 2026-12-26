package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigSetKeepsComments(t *testing.T) {
	e := newEnv(t)
	up := writeTestFile(t, filepath.Join(e.dir, "config", "msw", "config.yaml"),
		"# personal settings\n---\nkind: \"config\"\nversion: 1\n\n# Console output\noutput:\n  level: \"info\"  # error | warn | info\n  color: \"auto\"\n  # more output settings go here\nsources:\n  allow:\n    # my repos\n    - \"github.com/me/*\"\n# end of file\n")
	out, code := e.run("config", "set", "output.level", "debug", "--user")
	if code != 0 || !strings.Contains(out, "Set output.level in "+up) {
		t.Fatalf("set: %d\n%s", code, out)
	}
	want := "# personal settings\n---\nkind: \"config\"\nversion: 1\n" +
		"# Console output\noutput:\n  level: \"debug\"  # error | warn | info\n  color: \"auto\"\n" +
		"# more output settings go here\nsources:\n  allow:\n    # my repos\n    - \"github.com/me/*\"\n# end of file\n"
	if got := readTestFile(t, up); got != want {
		t.Fatalf("round trip:\n%s\nwant:\n%s", got, want)
	}
	if out, _ := e.run("config", "get", "output.level"); !strings.HasPrefix(out, "debug\n") {
		t.Fatalf("get: %s", out)
	}
	for _, kv := range [][2]string{{"privilege.keepalive", "120"}, {"output.show_unchanged", "true"}, {"sources.allow", "github.com/me/*,gitlab.com/me/*"}, {"binaries.sops", "/usr/bin/true"}, {"skip.debian", "dconf,packages.flatpak"}} {
		if out, code := e.run("config", "set", kv[0], kv[1], "--user"); code != 0 {
			t.Fatalf("set %s: %d\n%s", kv[0], code, out)
		}
	}
	got := readTestFile(t, up)
	for _, want := range []string{"  keepalive: 120\n", "  show_unchanged: true\n", "    - \"gitlab.com/me/*\"\n", "binaries:\n  sops: \"/usr/bin/true\"\n", "skip:\n  debian:\n    - \"dconf\"\n    - \"packages.flatpak\"\n", "    # my repos\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("user config lacks %q:\n%s", want, got)
		}
	}
	yamllintFiles(t, repoYamllint, up)

	for _, c := range []struct {
		args []string
		msg  string
	}{
		{[]string{"output.level", "loud", "--user"}, "must be one of"},
		{[]string{"privilege.keepalive", "soon", "--user"}, "expected an integer"},
		{[]string{"nope.key", "1", "--user"}, "unknown setting nope.key"},
		{[]string{"binaries", "x", "--user"}, "binaries is a map"},
		{[]string{"output.level", "debug"}, "exactly one of --user or --repo"},
	} {
		if out, code := e.run(append([]string{"config", "set"}, c.args...)...); code != 1 || !strings.Contains(out, c.msg) {
			t.Fatalf("set %v: %d\n%s", c.args, code, out)
		}
	}
	if got2 := readTestFile(t, up); got2 != got {
		t.Fatal("a rejected set changed the file")
	}

	sp := e.spec("")
	if out, code := e.run("config", "set", "binaries.sops", "/usr/bin/true", "--repo", "-s", sp); code != 1 || !strings.Contains(out, "not allowed in the repo config") {
		t.Fatalf("repo scope: %d\n%s", code, out)
	}
	if out, code := e.run("config", "set", "state.encrypt", "true", "--repo", "-s", sp); code != 0 {
		t.Fatalf("repo set: %d\n%s", code, out)
	}
	repo := readTestFile(t, filepath.Join(e.dir, "msw.yaml"))
	if repo != "---\nkind: \"config\"\nversion: 1\nstate:\n  encrypt: true\n" {
		t.Fatalf("new repo config:\n%s", repo)
	}
	if out, _ := e.run("config", "get", "state.encrypt", "-s", sp); !strings.HasPrefix(out, "true\n") {
		t.Fatalf("get repo value: %s", out)
	}
}
