package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofrs/flock"

	"msw/internal/runner"
	"msw/internal/state"
	"msw/internal/testsys"
)

func layer3(body string) string {
	return "---\nkind: \"layer\"\nversion: 1\n" + body
}

func hasAny3(out string, subs ...string) bool {
	for _, s := range subs {
		if strings.Contains(out, s) {
			return true
		}
	}
	return false
}

func (a *acc) runIn3(stdin string, args ...string) (string, int) {
	a.t.Helper()
	sys := a.system()
	sys.Runner = a.lin.Runner(a.fake)
	var out, errb bytes.Buffer
	code := execute(context.Background(), sys, args, strings.NewReader(stdin), &out, &errb)
	return out.String() + errb.String(), code
}

func TestAcc3ListMerging(t *testing.T) {
	t.Run("package-lists-union", func(t *testing.T) {
		e := newAcc(t)
		for _, n := range []string{"foo", "bar"} {
			e.apt.Installed[n] = &testsys.AptPkg{Version: "1.0"}
		}
		e.write("layers/a.yaml", layer3(pkgs("htop", "jq")+"    remove:\n      - \"foo\"\n"))
		sp := e.spec("include:\n  - \"layers/a.yaml\"\n" + pkgs("vim", "jq") + "    remove:\n      - \"bar\"\n")
		out, code := e.run("plan", "-s", sp)
		if code != 0 || !has(out, "+ htop", "+ jq", "+ vim", "- foo", "- bar", "3 to create") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
	})
	t.Run("exclude-inherited", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a.yaml", layer3(pkgs("htop", "vim", "jq")))
		sp := e.spec("include:\n  - \"layers/a.yaml\"\npackages:\n  system:\n    exclude:\n      - \"vim\"\n")
		out, code := e.run("plan", "-s", sp)
		if code != 0 || !has(out, "+ htop", "+ jq") || has(out, "vim") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
	})
	t.Run("exclude-interpolated", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a.yaml", layer3(pkgs("${editor}", "htop")))
		sp := e.spec("vars:\n  editor: \"vim\"\ninclude:\n  - \"layers/a.yaml\"\npackages:\n  system:\n    exclude:\n      - \"vim\"\n")
		out, code := e.run("plan", "-s", sp)
		if code != 0 || !has(out, "+ htop") || has(out, "vim") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
	})
	t.Run("version-conflict-warns", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["terraform"] = []string{"1.10.2-1", "1.9.8-1"}
		e.write("layers/a.yaml", layer3("packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.9.*\"\n"))
		sp := e.spec("include:\n  - \"layers/a.yaml\"\npackages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.10.*\"\n")
		out, code := e.run("plan", "-s", sp)
		if code != 0 || !has(out, "warning:", `"1.10.*" overrides "1.9.*"`, "+ terraform") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
		e.mustApply(sp)
		if v := e.apt.Get("terraform").Version; v != "1.10.2-1" {
			t.Fatalf("terraform %s, want the spec's pin", v)
		}
	})
	t.Run("protected-list-replaced", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["foo"] = &testsys.AptPkg{Version: "1.0"}
		e.write("layers/a.yaml", layer3("settings:\n  removal:\n    protected:\n      - \"foo\"\n"))
		rm := "packages:\n  system:\n    remove:\n      - \"foo\"\n"
		sp := e.spec("include:\n  - \"layers/a.yaml\"\n" + rm)
		if out, code := e.run("apply", "-s", sp); code != 3 || !e.apt.Has("foo") {
			t.Fatalf("layer protection: %d\n%s", code, out)
		}
		sp = e.spec("include:\n  - \"layers/a.yaml\"\nsettings:\n  removal:\n    protected:\n      - \"bar\"\n" + rm)
		e.mustApply(sp)
		if e.apt.Has("foo") {
			t.Fatal("the spec's protected list did not replace the layer's")
		}
	})
	t.Run("skip-and-hooks-union", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a.yaml", layer3("settings:\n  skip:\n    - \"dconf\"\nhooks:\n  pre_apply:\n    - \"echo from-layer\"\n"))
		sp := e.spec("include:\n  - \"layers/a.yaml\"\nsettings:\n  skip:\n    - \"services\"\nhooks:\n  pre_apply:\n    - \"echo from-spec\"\n" + pkgs("htop"))
		e.fake.Reset()
		out := e.mustApply(sp)
		if !has(out, "skip: dconf (settings.skip", "skip: services (settings.skip") {
			t.Fatalf("skips:\n%s", out)
		}
		if cmds := strings.Join(e.fake.Commands(), "\n"); !has(cmds, "echo from-layer", "echo from-spec") {
			t.Fatalf("hooks:\n%s", cmds)
		}
	})
	t.Run("update-managers-union", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["htop"] = []string{"3.3.0-1"}
		e.write("layers/a.yaml", layer3("update:\n  managers:\n    - \"packages.system\"\n"))
		sp := e.spec("include:\n  - \"layers/a.yaml\"\nupdate:\n  managers:\n    - \"packages.flatpak\"\n" + pkgs("htop"))
		e.mustApply(sp)
		e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
		if out, code := e.run("update", "-s", sp); code != 0 || e.apt.Get("htop").Version != "3.4.0-1" {
			t.Fatalf("update: %d htop=%s\n%s", code, e.apt.Get("htop").Version, out)
		}
	})
	t.Run("install-and-remove-conflict", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a.yaml", layer3(pkgs("htop")))
		sp := e.spec("include:\n  - \"layers/a.yaml\"\npackages:\n  system:\n    remove:\n      - \"htop\"\n")
		if out, code := e.run("validate", "-s", sp); code != 1 || !has(out, "htop", "both install and remove") {
			t.Fatalf("validate: %d\n%s", code, out)
		}
	})
}

func TestAcc3MapMerging(t *testing.T) {
	t.Run("later-layer-and-spec-win", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a.yaml", layer3("vars:\n  editor: \"vim\"\n"))
		e.write("layers/b.yaml", layer3("vars:\n  editor: \"nano\"\n"))
		inc := "include:\n  - \"layers/a.yaml\"\n  - \"layers/b.yaml\"\n"
		if out, code := e.run("plan", "-s", e.spec(inc+pkgs("${editor}"))); code != 0 || !has(out, "+ nano") || has(out, "vim") {
			t.Fatalf("later layer: %d\n%s", code, out)
		}
		if out, code := e.run("plan", "-s", e.spec(inc+"vars:\n  editor: \"emacs\"\n"+pkgs("${editor}"))); code != 0 || !has(out, "+ emacs") || has(out, "nano") {
			t.Fatalf("spec over layers: %d\n%s", code, out)
		}
	})
	t.Run("users-by-name", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a.yaml", layer3("users:\n  - name: \"tester\"\n    groups:\n      - \"audio\"\n"))
		sp := e.spec("include:\n  - \"layers/a.yaml\"\nusers:\n  - name: \"tester\"\n    groups:\n      - \"video\"\n")
		e.mustApply(sp)
		if !e.lin.MemberOf("tester", "audio") || !e.lin.MemberOf("tester", "video") {
			t.Fatalf("groups: audio=%v video=%v", e.lin.MemberOf("tester", "audio"), e.lin.MemberOf("tester", "video"))
		}
		e.converged(sp)
	})
	t.Run("services-deeply", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a.yaml", layer3("services:\n  keyd:\n    enabled: true\n"))
		sp := e.spec("include:\n  - \"layers/a.yaml\"\n" + pkgs("keyd") + "services:\n  keyd:\n    running: true\n")
		e.mustApply(sp)
		if u, _ := e.lin.Unit("keyd"); u.Enabled != "enabled" || !u.Active {
			t.Fatalf("keyd: %+v", u)
		}
	})
	t.Run("file-dest-conflict", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a/zshrc", "a\n")
		e.write("layers/b/zshrc", "b\n")
		e.write("files/zshrc", "spec\n")
		e.write("layers/a.yaml", layer3("files:\n  user:\n    a/zshrc: \"~/.zshrc\"\n"))
		e.write("layers/b.yaml", layer3("files:\n  user:\n    b/zshrc: \"~/.zshrc\"\n"))
		inc := "include:\n  - \"layers/a.yaml\"\n  - \"layers/b.yaml\"\n"
		if out, code := e.run("validate", "-s", e.spec(inc)); code != 1 || !has(out, "two sources for ~/.zshrc") {
			t.Fatalf("validate: %d\n%s", code, out)
		}
		sp := e.spec(inc + "files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
		e.mustApply(sp)
		if got := e.read("~/.zshrc"); got != "spec\n" {
			t.Fatalf("~/.zshrc = %q", got)
		}
	})
	t.Run("nested-includes", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/shell/zshrc", "from layer\n")
		e.write("layers/shell/inner.yaml", layer3("files:\n  user:\n    zshrc: \"~/.zshrc\"\n"))
		e.write("layers/outer.yaml", layer3("include:\n  - \"shell/inner.yaml\"\n"+pkgs("htop")))
		sp := e.spec("include:\n  - \"layers/outer.yaml\"\n")
		e.mustApply(sp)
		if e.read("~/.zshrc") != "from layer\n" || !e.apt.Has("htop") {
			t.Fatalf("zshrc=%q htop=%v", e.read("~/.zshrc"), e.apt.Has("htop"))
		}
	})
}

func TestAcc3Conditions(t *testing.T) {
	t.Run("users-services-repos-files", func(t *testing.T) {
		e := newAcc(t)
		e.write("files/zshrc", "z\n")
		fedora := "        when:\n          distro: \"fedora\"\n"
		sp := e.spec("users:\n  - name: \"tester\"\n    groups:\n      - \"audio\"\n      - name: \"video\"\n" + fedora +
			"  - name: \"ghost\"\n    shell: \"/bin/sh\"\n    when:\n      distro: \"fedora\"\n" +
			"services:\n  keyd:\n    enabled: true\n    when:\n      distro: \"fedora\"\n" +
			"repos:\n  apt:\n    corp:\n      uris: \"https://apt.example.com\"\n      suites: \"trixie\"\n      when:\n        distro: \"fedora\"\n" +
			"files:\n  user:\n    files/zshrc:\n      dest: \"~/.zshrc\"\n      when:\n        distro: \"fedora\"\n")
		out, code := e.run("plan", "-s", sp)
		if code != 0 || !has(out, "tester/group/audio", "1 to create") || hasAny3(out, "video", "ghost", "keyd", "corp", "zshrc") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
	})
	t.Run("id-like-and-negation", func(t *testing.T) {
		e := newAcc(t)
		e.facts.Distro, e.facts.IDLike, e.facts.Hostname = "ubuntu", []string{"debian"}, "work-1"
		sp := e.spec("packages:\n  system:\n    install:\n" +
			"      - name: \"a1\"\n        when:\n          distro: \"debian\"\n" +
			"      - name: \"a2\"\n        when:\n          hostname: \"!work-*\"\n" +
			"      - name: \"a3\"\n        when:\n          distro:\n            - \"fedora\"\n            - \"ubuntu\"\n" +
			"      - name: \"a4\"\n        when:\n          os: \"linux\"\n          wsl: true\n" +
			"      - debian: \"7zip\"\n        fedora: \"p7zip-plugins\"\n" +
			"      - fedora: \"dnf-plugins-core\"\n")
		out, code := e.run("plan", "-s", sp)
		if code != 0 || !has(out, "+ a1", "+ a3", "+ 7zip", "3 to create") || hasAny3(out, "a2", "a4", "p7zip", "dnf-plugins") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
	})
	t.Run("layers-includes-globs", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/glob/a.yaml", layer3(pkgs("ga")))
		e.write("layers/glob/b.yaml", layer3(pkgs("gb")))
		e.write("layers/fedora.yaml", layer3("when:\n  distro: \"fedora\"\n"+pkgs("fa")))
		e.write("layers/gnome.yaml", layer3(pkgs("gnome-tweaks")))
		sp := e.spec("include:\n  - \"layers/glob/*.yaml\"\n  - \"layers/fedora.yaml\"\n  - path: \"layers/gnome.yaml\"\n    when:\n      desktop: \"gnome\"\n")
		out, code := e.run("plan", "-s", sp)
		if code != 0 || !has(out, "+ ga", "+ gb", "2 to create") || hasAny3(out, "+ fa", "gnome-tweaks") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
		e.facts.Desktop = "gnome"
		if out, code := e.run("plan", "-s", sp); code != 0 || !has(out, "+ gnome-tweaks") {
			t.Fatalf("plan on gnome: %d\n%s", code, out)
		}
	})
}

func TestAcc3Variables(t *testing.T) {
	t.Run("dollar-escape", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec("vars:\n  who: \"world\"\nfiles:\n  user:\n    greet:\n      dest: \"~/.greet\"\n      content: \"hello ${who} $${HOME}\\n\"\n")
		e.mustApply(sp)
		if got := e.read("~/.greet"); got != "hello world ${HOME}\n" {
			t.Fatalf("~/.greet = %q", got)
		}
		e.converged(sp)
	})
	t.Run("map-keys", func(t *testing.T) {
		e := newAcc(t)
		e.write("files/${name}", "literal\n")
		e.write("files/other", "interpolated\n")
		sp := e.spec("vars:\n  name: \"other\"\nfiles:\n  user:\n    \"files/${name}\": \"~/.out\"\n")
		e.mustApply(sp)
		if got := e.read("~/.out"); got != "literal\n" {
			t.Fatalf("~/.out = %q", got)
		}
	})
	t.Run("env-source", func(t *testing.T) {
		e := newAcc(t)
		e.write("dotfiles/zshrc", "from env\n")
		t.Setenv("MSW_T3_DOTS", filepath.Join(e.dir, "dotfiles"))
		sp := e.spec("files:\n  user:\n    \"$MSW_T3_DOTS/zshrc\": \"~/.zshrc\"\n")
		e.mustApply(sp)
		if got := e.read("~/.zshrc"); got != "from env\n" {
			t.Fatalf("~/.zshrc = %q", got)
		}
		e.converged(sp)
	})
	t.Run("unknown", func(t *testing.T) {
		e := newAcc(t)
		out, code := e.run("validate", "-s", e.spec(pkgs("${nope}")))
		if code != 1 || !has(out, "unknown variable ${nope}") {
			t.Fatalf("validate: %d\n%s", code, out)
		}
	})
	t.Run("builtins", func(t *testing.T) {
		e := newAcc(t)
		t.Setenv("MSW_T3_NAME", "envval")
		sp := e.spec("files:\n  user:\n    facts:\n      dest: \"~/.facts\"\n      content: \"${facts.home}|${facts.user}|${facts.hostname}|${facts.distro}|${facts.codename}|${facts.version}|${facts.arch}|${env.MSW_T3_NAME}\\n\"\n")
		e.mustApply(sp)
		if got, want := e.read("~/.facts"), e.home+"|tester|debian|debian|trixie|13|amd64|envval\n"; got != want {
			t.Fatalf("~/.facts = %q, want %q", got, want)
		}
		if out, code := e.run("validate", "-s", e.spec(pkgs("${env.MSW_T3_UNSET}"))); code != 1 || !has(out, "MSW_T3_UNSET") {
			t.Fatalf("unset env: %d\n%s", code, out)
		}
	})
}

func TestAcc3SavedPlans(t *testing.T) {
	t.Run("different-var", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec("vars:\n  tool: \"htop\"\n" + pkgs("${tool}"))
		pf := filepath.Join(e.dir, "plan.yaml")
		if out, code := e.run("plan", "-s", sp, "--var", "tool=jq", "--out", pf); code != 0 {
			t.Fatalf("plan --out: %d\n%s", code, out)
		}
		if out, code := e.run("apply", pf, "--var", "tool=tree"); code != 1 || e.apt.Has("tree") || e.apt.Has("jq") {
			t.Fatalf("apply with another --var value: %d\n%s", code, out)
		}
		if out, code := e.run("apply", pf, "--var", "tool=jq"); code != 0 || !e.apt.Has("jq") {
			t.Fatalf("apply with the same --var: %d\n%s", code, out)
		}
	})
	t.Run("skips", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(pkgs("htop", "vim"))
		pf := filepath.Join(e.dir, "plan.yaml")
		if out, code := e.run("plan", "-s", sp, "-x", "packages.system:vim", "--out", pf); code != 0 {
			t.Fatalf("plan --out: %d\n%s", code, out)
		}
		if out, code := e.run("apply", pf, "-x", "packages.system:vim"); code != 1 || !has(out, "records --skip") {
			t.Fatalf("apply with -x: %d\n%s", code, out)
		}
		if out, code := e.run("apply", pf); code != 0 || !e.apt.Has("htop") || e.apt.Has("vim") {
			t.Fatalf("apply saved plan: %d\n%s", code, out)
		}
	})
	t.Run("skip-sensitive", func(t *testing.T) {
		e, setSecret := secretsEnv(t)
		setSecret("s3cret-saved-9d0e")
		e.write("files/netrc.tmpl", "password {{ secret \"token\" }}\n")
		sp := e.spec(netrcSpec + pkgs("htop"))
		t.Setenv("SOPS_AGE_KEY", "")
		pf := filepath.Join(e.dir, "plan.yaml")
		if out, code := e.run("plan", "-s", sp, "--skip-sensitive", "--out", pf); code != 0 {
			t.Fatalf("plan --out: %d\n%s", code, out)
		}
		if out, code := e.run("apply", pf); code != 0 || !e.apt.Has("htop") || e.read("~/.netrc") != "<missing>" {
			t.Fatalf("apply saved plan: %d\n%s", code, out)
		}
	})
}

func TestAcc3Skips(t *testing.T) {
	t.Run("wins-over-target", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(pkgs("htop", "vim"))
		out, code := e.run("apply", "-s", sp, "packages.system:htop", "-x", "packages.system:htop")
		if code != 0 || e.apt.Has("htop") || e.apt.Has("vim") {
			t.Fatalf("apply: %d\n%s", code, out)
		}
	})
	t.Run("check", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(pkgs("htop", "vim"))
		e.mustApply(sp)
		e.apt.Uninstall("htop")
		if out, code := e.run("check", "-s", sp); code != 2 {
			t.Fatalf("check: %d\n%s", code, out)
		}
		if out, code := e.run("check", "-s", sp, "packages.system:vim"); code != 0 {
			t.Fatalf("check vim: %d\n%s", code, out)
		}
		if out, code := e.run("plan", "-s", sp); code != 0 || !has(out, "htop") {
			t.Fatalf("plan without --detailed-exitcode: %d\n%s", code, out)
		}
		t.Setenv("MSW_SKIP", "dconf,packages.system")
		if out, code := e.run("check", "-s", sp); code != 0 {
			t.Fatalf("MSW_SKIP check: %d\n%s", code, out)
		}
	})
	t.Run("exclusive", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["vim"] = &testsys.AptPkg{Version: "2:9.1-1"}
		e.apt.Installed["tmux"] = &testsys.AptPkg{Version: "3.4-1"}
		sp := e.spec("packages:\n  system:\n    exclusive: true\n    install:\n      - \"htop\"\n")
		e.mustApply(sp, "--allow-collateral", "-x", "packages.system:vim")
		if !e.apt.Has("vim") || e.apt.Has("tmux") || !e.apt.Has("htop") {
			t.Fatalf("vim=%v tmux=%v htop=%v", e.apt.Has("vim"), e.apt.Has("tmux"), e.apt.Has("htop"))
		}
	})
	t.Run("destroy", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(pkgs("htop", "vim"))
		e.mustApply(sp)
		out, code := e.run("destroy", "-s", sp, "-y", "--confirm", "debian", "-x", "packages.system:vim")
		if code != 0 || e.apt.Has("htop") || !e.apt.Has("vim") {
			t.Fatalf("destroy -x: %d\n%s", code, out)
		}
		if out, _ := e.run("state", "list", "-s", sp); out != "packages.system:vim\n" {
			t.Fatalf("state:\n%s", out)
		}
	})
}

func TestAcc3ProtectedPackages(t *testing.T) {
	t.Run("named-in-remove", func(t *testing.T) {
		for name, p := range map[string]*testsys.AptPkg{
			"base-files": {Version: "13.5", Priority: "required", Essential: true},
			"apt":        {Version: "3.0", Priority: "important"},
			"gnome-core": {Version: "1"},
		} {
			t.Run(name, func(t *testing.T) {
				e := newAcc(t)
				e.apt.Installed[name] = p
				sp := e.spec("settings:\n  removal:\n    protected:\n      - \"gnome-core\"\npackages:\n  system:\n    remove:\n      - \"" + name + "\"\n")
				e.fake.Reset()
				out, code := e.run("apply", "-s", sp, "--allow-collateral")
				if code != 3 || !e.apt.Has(name) || len(e.fake.Mutations()) != 0 {
					t.Fatalf("apply: %d mutations=%v\n%s", code, e.fake.Mutations(), out)
				}
			})
		}
	})
	t.Run("dropped-from-spec", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["gnome-core"] = &testsys.AptPkg{Version: "1"}
		prot := "settings:\n  removal:\n    protected:\n      - \"gnome-core\"\n"
		e.mustApply(e.spec(prot + pkgs("gnome-core", "htop")))
		sp := e.spec(prot + pkgs("htop"))
		out, code := e.run("plan", "-s", sp)
		if code != 3 || !has(out, "x gnome-core") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
		if out, code := e.run("apply", "-s", sp); code != 3 || !e.apt.Has("gnome-core") {
			t.Fatalf("apply: %d\n%s", code, out)
		}
	})
	t.Run("destroy", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["gnome-core"] = &testsys.AptPkg{Version: "1"}
		sp := e.spec("settings:\n  removal:\n    protected:\n      - \"gnome-core\"\n" + pkgs("gnome-core", "htop"))
		e.mustApply(sp)
		out, code := e.run("destroy", "-s", sp, "-y", "--confirm", "debian")
		if code != 3 || !e.apt.Has("gnome-core") {
			t.Fatalf("destroy: %d\n%s", code, out)
		}
	})
	t.Run("exclusive-keeps", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["gnome-core"] = &testsys.AptPkg{Version: "1"}
		e.apt.Installed["vim"] = &testsys.AptPkg{Version: "2:9.1-1"}
		sp := e.spec("settings:\n  removal:\n    protected:\n      - \"gnome-core\"\npackages:\n  system:\n    exclusive: true\n    install:\n      - \"htop\"\n")
		out, code := e.run("apply", "-s", sp, "--allow-collateral")
		if code != 0 || !e.apt.Has("gnome-core") || e.apt.Has("vim") || !has(out, "kept gnome-core") {
			t.Fatalf("apply: %d gnome-core=%v vim=%v\n%s", code, e.apt.Has("gnome-core"), e.apt.Has("vim"), out)
		}
	})
	t.Run("held-collateral", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["libfoo"] = &testsys.AptPkg{Version: "1.0", RDeps: []string{"foo"}}
		e.apt.Installed["foo"] = &testsys.AptPkg{Version: "1.0", Held: true}
		sp := e.spec("packages:\n  system:\n    remove:\n      - \"libfoo\"\n")
		if out, code := e.run("apply", "-s", sp, "--allow-collateral"); code != 3 || !e.apt.Has("libfoo") || !e.apt.Has("foo") {
			t.Fatalf("held collateral: %d\n%s", code, out)
		}
	})
	t.Run("privilege-method", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["sudo"] = &testsys.AptPkg{Version: "1.9.16"}
		e.apt.Installed["doas"] = &testsys.AptPkg{Version: "6.8"}
		e.write("config/msw/config.yaml", "---\nkind: \"config\"\nversion: 1\nprivilege:\n  method: \"doas\"\n")
		if out, code := e.run("apply", "-s", e.spec("packages:\n  system:\n    remove:\n      - \"doas\"\n")); code != 3 || !e.apt.Has("doas") {
			t.Fatalf("remove doas: %d\n%s", code, out)
		}
		e.mustApply(e.spec("packages:\n  system:\n    remove:\n      - \"sudo\"\n"))
		if e.apt.Has("sudo") {
			t.Fatal("sudo not removed while msw uses doas")
		}
	})
}

func TestAcc3SystemPackages(t *testing.T) {
	t.Run("adopt-marks-manual", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["libfoo"] = &testsys.AptPkg{Version: "1.0", Auto: true}
		sp := e.spec(pkgs("libfoo"))
		e.mustApply(sp)
		if e.apt.Get("libfoo").Auto {
			t.Fatal("adopted package still marked auto")
		}
		if out, _ := e.run("state", "show", "-s", sp, "packages.system:libfoo"); !has(out, "origin: \"adopted\"") {
			t.Fatalf("state:\n%s", out)
		}
	})
	t.Run("exact-version", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["terraform"] = []string{"1.10.0-1", "1.9.8-1", "1.9.7-1"}
		sp := e.spec("packages:\n  system:\n    install:\n      - name: \"terraform\"\n        version: \"1.9.7-1\"\n")
		e.mustApply(sp)
		if v := e.apt.Get("terraform").Version; v != "1.9.7-1" {
			t.Fatalf("terraform %s", v)
		}
		e.converged(sp)
		if out, code := e.run("update", "-s", sp); code != 0 || e.apt.Get("terraform").Version != "1.9.7-1" {
			t.Fatalf("update moved a pinned package: %d\n%s", code, out)
		}
	})
	t.Run("drop-held", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec("packages:\n  system:\n    install:\n      - name: \"htop\"\n        hold: true\n      - \"vim\"\n")
		e.mustApply(sp)
		if !e.apt.Get("htop").Held {
			t.Fatal("htop not held")
		}
		sp = e.spec(pkgs("vim"))
		e.mustApply(sp)
		if e.apt.Has("htop") {
			t.Fatal("held package not uninstalled")
		}
		e.converged(sp)
	})
	t.Run("remove-list-leaves-state", func(t *testing.T) {
		e := newAcc(t)
		e.mustApply(e.spec(pkgs("htop", "vim")))
		sp := e.spec(pkgs("vim") + "    remove:\n      - \"htop\"\n")
		e.mustApply(sp)
		if out, _ := e.run("state", "list", "-s", sp); e.apt.Has("htop") || out != "packages.system:vim\n" {
			t.Fatalf("htop=%v state=%q", e.apt.Has("htop"), out)
		}
		e.converged(sp)
	})
	t.Run("autoremove-full-upgrade", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["htop"] = []string{"3.3.0-1"}
		sp := e.spec("settings:\n  packages:\n    autoremove: true\nupdate:\n  full_upgrade: true\n" + pkgs("htop", "vim"))
		e.mustApply(sp)
		e.fake.Reset()
		sp = e.spec("settings:\n  packages:\n    autoremove: true\nupdate:\n  full_upgrade: true\n" + pkgs("htop"))
		e.mustApply(sp)
		if cmds := strings.Join(e.fake.Mutations(), "\n"); !has(cmds, "apt-get remove", "autoremove") {
			t.Fatalf("autoremove not run:\n%s", cmds)
		}
		e.fake.Reset()
		e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
		if out, code := e.run("update", "-s", sp); code != 0 || !has(strings.Join(e.fake.Mutations(), "\n"), "full-upgrade") || e.apt.Get("htop").Version != "3.4.0-1" {
			t.Fatalf("update with full_upgrade: %d\n%s\n%s", code, out, strings.Join(e.fake.Mutations(), "\n"))
		}
	})
}

func TestAcc3Update(t *testing.T) {
	t.Run("address-only", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["htop"] = []string{"3.3.0-1"}
		e.apt.Available["vim"] = []string{"9.1-1"}
		sp := e.spec(pkgs("htop", "vim"))
		e.mustApply(sp)
		e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
		e.apt.Available["vim"] = []string{"9.2-1", "9.1-1"}
		out, code := e.run("update", "-s", sp, "packages.system:htop")
		if code != 0 || e.apt.Get("htop").Version != "3.4.0-1" || e.apt.Get("vim").Version != "9.1-1" || !has(out, "packages.system:htop  3.3.0-1 -> 3.4.0-1") {
			t.Fatalf("update: %d htop=%s vim=%s\n%s", code, e.apt.Get("htop").Version, e.apt.Get("vim").Version, out)
		}
		if out, _ := e.run("state", "show", "-s", sp, "packages.system:htop"); !has(out, "3.4.0-1") {
			t.Fatalf("state:\n%s", out)
		}
	})
	t.Run("address-keeps-hold", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["htop"] = []string{"3.3.0-1"}
		sp := e.spec("packages:\n  system:\n    install:\n      - name: \"htop\"\n        hold: true\n")
		e.mustApply(sp)
		e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
		out, code := e.run("update", "-s", sp, "packages.system:htop")
		if p := e.apt.Get("htop"); code != 0 || p.Version != "3.3.0-1" || !p.Held {
			t.Fatalf("update: %d %+v\n%s", code, p, out)
		}
	})
	t.Run("skip-wins", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["htop"] = []string{"3.3.0-1"}
		sp := e.spec(pkgs("htop"))
		e.mustApply(sp)
		e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
		out, code := e.run("update", "-s", sp, "packages.system:htop", "-x", "packages.system:htop")
		if code != 0 || e.apt.Get("htop").Version != "3.3.0-1" {
			t.Fatalf("update: %d htop=%s\n%s", code, e.apt.Get("htop").Version, out)
		}
	})
	t.Run("managers", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["htop"] = []string{"3.3.0-1"}
		sp := e.spec("update:\n  managers:\n    - \"packages.flatpak\"\n" + pkgs("htop"))
		e.mustApply(sp)
		e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
		if out, code := e.run("update", "-s", sp); code != 0 || e.apt.Get("htop").Version != "3.3.0-1" {
			t.Fatalf("update: %d htop=%s\n%s", code, e.apt.Get("htop").Version, out)
		}
	})
	t.Run("apply-update-flag", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["htop"] = []string{"3.3.0-1"}
		e.mustApply(e.spec(pkgs("htop")))
		e.apt.Available["htop"] = []string{"3.4.0-1", "3.3.0-1"}
		sp := e.spec(pkgs("htop", "jq"))
		out := e.mustApply(sp, "--update")
		if e.apt.Get("htop").Version != "3.4.0-1" || !e.apt.Has("jq") || !has(out, "3.3.0-1 -> 3.4.0-1") {
			t.Fatalf("apply --update: htop=%s jq=%v\n%s", e.apt.Get("htop").Version, e.apt.Has("jq"), out)
		}
	})
}

func TestAcc3StateCommands(t *testing.T) {
	t.Run("rm", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(pkgs("htop", "vim"))
		e.mustApply(sp)
		e.fake.Reset()
		if out, code := e.run("state", "rm", "-s", sp, "packages.system:htop"); code != 0 || !has(out, "Forgot packages.system:htop") {
			t.Fatalf("state rm: %d\n%s", code, out)
		}
		if m := e.fake.Mutations(); len(m) != 0 || !e.apt.Has("htop") {
			t.Fatalf("state rm touched the system: %v", m)
		}
		if out, code := e.run("plan", "-s", sp); code != 0 || !has(out, "= htop", "1 to adopt") {
			t.Fatalf("plan after rm: %d\n%s", code, out)
		}
		if out, code := e.run("state", "rm", "-s", sp, "packages.system:nope"); code != 1 || !has(out, "nothing in state matches") {
			t.Fatalf("rm unknown: %d\n%s", code, out)
		}
	})
	t.Run("mv", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(pkgs("htop", "vim"))
		e.mustApply(sp)
		for _, c := range []struct{ from, to, want string }{
			{"packages.system:htop", "packages.brew:htop", "cannot move"},
			{"packages.system:htop", "packages.system:vim", "already in state"},
			{"packages.system:nope", "packages.system:other", "not in state"},
		} {
			if out, code := e.run("state", "mv", "-s", sp, c.from, c.to); code != 1 || !has(out, c.want) {
				t.Errorf("mv %s %s: %d\n%s", c.from, c.to, code, out)
			}
		}
		if out, _ := e.run("state", "list", "-s", sp); out != "packages.system:htop\npackages.system:vim\n" {
			t.Fatalf("state after rejected moves:\n%s", out)
		}
	})
	t.Run("import", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
		sp := e.spec(pkgs("htop", "vim"))
		for _, c := range []struct{ addr, want string }{
			{"packages.system:jq", "not in the spec"},
			{"packages.system:vim", "not present on the system"},
		} {
			if out, code := e.run("state", "import", "-s", sp, c.addr); code != 1 || !has(out, c.want) {
				t.Errorf("import %s: %d\n%s", c.addr, code, out)
			}
		}
		e.fake.Reset()
		if out, code := e.run("state", "import", "-s", sp, "packages.system:htop"); code != 0 || len(e.fake.Mutations()) != 0 {
			t.Fatalf("import: %d %v\n%s", code, e.fake.Mutations(), out)
		}
		if out, _ := e.run("state", "list", "-s", sp); out != "packages.system:htop\n" {
			t.Fatalf("state:\n%s", out)
		}
		if out, code := e.run("state", "import", "-s", sp, "packages.system:htop"); code != 1 || !has(out, "already in state") {
			t.Fatalf("import twice: %d\n%s", code, out)
		}
	})
	t.Run("list-and-export", func(t *testing.T) {
		e := newAcc(t)
		e.write("files/zshrc", "z\n")
		sp := e.spec(keydChain + "files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
		e.mustApply(sp)
		if out, _ := e.run("state", "list", "-s", sp, "packages.system:k*", "files"); out != "files:~/.zshrc\npackages.system:keyd\n" && out != "packages.system:keyd\nfiles:~/.zshrc\n" {
			t.Fatalf("state list:\n%s", out)
		}
		out, _ := e.run("state", "export", "-s", sp)
		if !has(out, "kind: \"state\"", "packages.system:", "keyd") {
			t.Fatalf("state export:\n%s", out)
		}
	})
}

func TestAcc3Services(t *testing.T) {
	t.Run("drop-restores", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(keydChain)
		e.mustApply(sp)
		if u, _ := e.lin.Unit("keyd"); u.Enabled != "enabled" || !u.Active {
			t.Fatalf("keyd after apply: %+v", u)
		}
		sp = e.spec(pkgs("keyd", "htop"))
		e.mustApply(sp)
		if u, ok := e.lin.Unit("keyd"); !ok || u.Enabled != "disabled" || u.Active {
			t.Fatalf("keyd after drop: %+v", u)
		}
		e.converged(sp)
	})
	t.Run("unit-kinds", func(t *testing.T) {
		e := newAcc(t)
		e.lin.Units["static-thing.service"] = &testsys.Unit{Enabled: "static"}
		e.lin.Units["rt.service"] = &testsys.Unit{Enabled: "enabled-runtime", Active: true}
		if out, code := e.run("plan", "-s", e.spec("services:\n  static-thing:\n    enabled: true\n")); code != 1 || !has(out, "static") {
			t.Fatalf("enabled on a static unit: %d\n%s", code, out)
		}
		e.mustApply(e.spec("services:\n  static-thing:\n    running: true\n"))
		if u, _ := e.lin.Unit("static-thing"); !u.Active {
			t.Fatalf("static unit not started: %+v", u)
		}
		sp := e.spec("services:\n  rt:\n    enabled: true\n")
		if out, code := e.run("plan", "-s", sp, "--detailed-exitcode"); code != 2 || !has(out, "rt") {
			t.Fatalf("enabled-runtime counts as enabled: %d\n%s", code, out)
		}
		e.mustApply(sp)
		if u, _ := e.lin.Unit("rt"); u.Enabled != "enabled" {
			t.Fatalf("rt: %+v", u)
		}
	})
	t.Run("crash", func(t *testing.T) {
		e := newAcc(t)
		e.lin.Units["flaky.service"] = &testsys.Unit{Enabled: "disabled", Crash: true}
		sp := e.spec("services:\n  flaky:\n    running: true\n")
		out, code := e.run("apply", "-s", sp)
		if code != 1 || !has(out, "flaky") {
			t.Fatalf("apply: %d\n%s", code, out)
		}
		if out, _ := e.run("state", "show", "-s", sp, "services:flaky"); !has(out, "previous:") {
			t.Fatalf("previous state not recorded:\n%s", out)
		}
		e.lin.Units["flaky.service"].Crash = false
		e.mustApply(sp)
		if u, _ := e.lin.Unit("flaky"); !u.Active {
			t.Fatalf("flaky after fix: %+v", u)
		}
		e.mustApply(e.spec(""))
		if u, _ := e.lin.Unit("flaky"); u.Active || u.Enabled != "disabled" {
			t.Fatalf("flaky after drop: %+v", u)
		}
	})
}

func TestAcc3UsersAndSystem(t *testing.T) {
	t.Run("groups", func(t *testing.T) {
		e := newAcc(t)
		e.lin.Users["tester"].Groups = append(e.lin.Users["tester"].Groups, "video")
		sp := e.spec("users:\n  - name: \"tester\"\n    groups:\n      - \"audio\"\n")
		out := e.mustApply(sp)
		if !e.lin.MemberOf("tester", "audio") || !has(out, "log out and back in") {
			t.Fatalf("join audio:\n%s", out)
		}
		sp = e.spec("users:\n  - name: \"tester\"\n    remove_groups:\n      - \"video\"\n")
		e.mustApply(sp)
		if !e.lin.MemberOf("tester", "audio") || e.lin.MemberOf("tester", "video") {
			t.Fatalf("audio=%v video=%v", e.lin.MemberOf("tester", "audio"), e.lin.MemberOf("tester", "video"))
		}
		e.converged(sp)
	})
	t.Run("shell", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec("users:\n  - name: \"tester\"\n    shell: \"/bin/sh\"\n")
		e.mustApply(sp)
		if s := e.lin.Shell("tester"); s != "/bin/sh" {
			t.Fatalf("shell %s", s)
		}
		e.mustApply(e.spec(""))
		if s := e.lin.Shell("tester"); s != "/bin/bash" {
			t.Fatalf("shell after drop %s", s)
		}
	})
	t.Run("system-set", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec("system:\n  keymap: \"de\"\n")
		e.mustApply(sp)
		if e.lin.Keymap != "de" {
			t.Fatalf("keymap %s", e.lin.Keymap)
		}
		e.converged(sp)
	})
	t.Run("system-forget", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec("system:\n  keymap: \"de\"\n")
		e.mustApply(sp)
		sp = e.spec("")
		e.mustApply(sp)
		if out, _ := e.run("state", "list", "-s", sp); e.lin.Keymap != "de" || out != "" {
			t.Fatalf("after drop: keymap=%s state=%q", e.lin.Keymap, out)
		}
	})
}

func TestAcc3PlanMarksEachAction(t *testing.T) {
	e := newAcc(t)
	e.mustApply(e.spec(pkgs("htop", "curl")))
	e.apt.Uninstall("htop")
	e.apt.Installed["tmux"] = &testsys.AptPkg{Version: "3.4-1"}
	e.apt.Installed["foo"] = &testsys.AptPkg{Version: "1.0"}
	e.apt.Installed["base-files"] = &testsys.AptPkg{Version: "13.5", Priority: "required", Essential: true}
	sp := e.spec("packages:\n  system:\n    install:\n      - \"htop\"\n      - \"jq\"\n      - \"tmux\"\n      - name: \"curl\"\n        hold: true\n    remove:\n      - \"foo\"\n      - \"base-files\"\n")
	out, code := e.run("plan", "-s", sp)
	for _, want := range []string{"! htop", "+ jq", "= tmux", "~ curl", "- foo", "x base-files"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q", want)
		}
	}
	if code != 3 || t.Failed() {
		t.Fatalf("plan: %d\n%s", code, out)
	}
}

func TestAcc3InteractiveSelectionAddsDependencies(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(keydChain)
	e.interactive()
	out, code := e.runIn3("s\n3\n", "apply", "-s", sp)
	if code != 0 || !has(out, " 3) + services:keyd") || !e.apt.Has("keyd") || e.apt.Has("htop") {
		t.Fatalf("select: %d keyd=%v htop=%v\n%s", code, e.apt.Has("keyd"), e.apt.Has("htop"), out)
	}
	if u, _ := e.lin.Unit("keyd"); !u.Active {
		t.Fatalf("keyd not started: %+v", u)
	}
}

func TestAcc3RunOptions(t *testing.T) {
	t.Run("root-refused", func(t *testing.T) {
		e := newAcc(t)
		e.facts.Root = true
		sp := e.spec(pkgs("htop"))
		if out, code := e.run("plan", "-s", sp); code != 1 || !has(out, "--allow-root") {
			t.Fatalf("plan as root: %d\n%s", code, out)
		}
		if out, code := e.run("plan", "-s", sp, "--allow-root"); code != 0 || !has(out, "+ htop") {
			t.Fatalf("plan --allow-root: %d\n%s", code, out)
		}
	})
	t.Run("lock", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(pkgs("htop"))
		l := flock.New(state.LockPath(filepath.Join(e.dir, "debian.state.yaml")))
		if err := os.MkdirAll(filepath.Dir(l.Path()), 0o700); err != nil {
			t.Fatal(err)
		}
		if ok, err := l.TryLock(); !ok || err != nil {
			t.Fatalf("lock: %v %v", ok, err)
		}
		out, code := e.run("apply", "-s", sp)
		_ = l.Unlock()
		if code != 1 || e.apt.Has("htop") || !has(out, "another msw run holds the lock") {
			t.Fatalf("apply while locked: %d\n%s", code, out)
		}
		e.mustApply(sp)
	})
	t.Run("fail-fast", func(t *testing.T) {
		for _, ff := range []bool{false, true} {
			e := newAcc(t)
			e.apt.Unavailable["nope"] = true
			e.write("files/zshrc", "z\n")
			sp := e.spec(pkgs("nope") + "files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
			args := []string{"apply", "-s", sp}
			if ff {
				args = append(args, "--fail-fast")
			}
			out, code := e.run(args...)
			if written := e.read("~/.zshrc") != "<missing>"; code != 1 || written == ff {
				t.Fatalf("--fail-fast=%v: %d zshrc written=%v\n%s", ff, code, written, out)
			}
		}
	})
	t.Run("verbose", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec(pkgs("htop"))
		if out := e.mustApply(sp); has(out, "apt-get install") {
			t.Fatalf("commands shown without -v:\n%s", out)
		}
		if out := e.mustApply(e.spec(pkgs("htop", "jq")), "-v"); !has(out, "apt-get install", "jq") {
			t.Fatalf("-v:\n%s", out)
		}
	})
	t.Run("logs", func(t *testing.T) {
		e := newAcc(t)
		e.mustApply(e.spec(pkgs("htop")))
		logs, _ := filepath.Glob(filepath.Join(e.dir, "state", "msw", "logs", "*"))
		if len(logs) == 0 {
			t.Fatal("no log under $XDG_STATE_HOME/msw/logs")
		}
	})
	t.Run("adopt-without-sudo", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
		e.write("files/zshrc", "z\n")
		sp := e.spec(pkgs("htop") + "files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
		e.mustApply(sp)
		if e.sudo != 0 {
			t.Fatalf("adopting and user files asked for sudo %d times", e.sudo)
		}
		e.mustApply(e.spec(pkgs("htop", "jq") + "files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n"))
		if e.sudo != 1 {
			t.Fatalf("installing asked for sudo %d times", e.sudo)
		}
	})
}

func TestAcc3Secrets(t *testing.T) {
	t.Run("command-line", func(t *testing.T) {
		const s = "s3cret-hook-4d5e"
		e, setSecret := secretsEnv(t)
		setSecret(s)
		for _, body := range []string{
			"hooks:\n  pre_apply:\n    - \"echo ${secret.token}\"\n",
			"files:\n  user:\n    files/a:\n      dest: \"~/.a\"\n      on_change: \"notify ${secret.token}\"\n",
		} {
			e.write("files/a", "a\n")
			sp := e.spec("include:\n  - \"layers/secrets.sops.yaml\"\n" + body)
			out, code := e.run("validate", "-s", sp)
			if code != 1 || !has(out, "sensitive") || has(out, s) {
				t.Errorf("validate %q: %d\n%s", body, code, out)
			}
		}
	})
	t.Run("mode-0600", func(t *testing.T) {
		e, setSecret := secretsEnv(t)
		setSecret("s3cret-mode-1a2b")
		e.write("files/netrc.tmpl", "password {{ secret \"token\" }}\n")
		e.mustApply(e.spec(netrcSpec))
		st, err := os.Stat(filepath.Join(e.home, ".netrc"))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("~/.netrc mode: %v %v", st.Mode(), err)
		}
	})
	t.Run("require-encrypted", func(t *testing.T) {
		e := newAcc(t)
		plain := "secrets:\n  token: \"plain-value\"\n"
		if out, code := e.run("validate", "-s", e.spec("settings:\n  secrets:\n    require_encrypted: true\n"+plain)); code != 1 || !has(out, "secrets.token is plaintext") {
			t.Fatalf("spec settings: %d\n%s", code, out)
		}
		e.write("layers/strict.yaml", layer3("settings:\n  secrets:\n    require_encrypted: true\n"))
		if out, code := e.run("validate", "-s", e.spec("include:\n  - \"layers/strict.yaml\"\n"+plain)); code != 1 || !has(out, "secrets.token is plaintext") {
			t.Fatalf("layer settings: %d\n%s", code, out)
		}
		if out, code := e.run("validate", "-s", e.spec("settings:\n  secrets:\n    require_encrypted: false\n"+plain)); code != 0 {
			t.Fatalf("require_encrypted false: %d\n%s", code, out)
		}
	})
	t.Run("render-decrypt", func(t *testing.T) {
		const s = "s3cret-render-ok-3c4d"
		e, setSecret := secretsEnv(t)
		setSecret(s)
		sp := e.spec("include:\n  - \"layers/secrets.sops.yaml\"\n")
		if out, code := e.run("render", "-s", sp); code != 0 || has(out, s) {
			t.Fatalf("render: %d\n%s", code, out)
		}
		if out, code := e.run("render", "-s", sp, "--decrypt"); code != 0 || !has(out, s) {
			t.Fatalf("render --decrypt: %d\n%s", code, out)
		}
	})
	t.Run("identity", func(t *testing.T) {
		e, setSecret := secretsEnv(t)
		setSecret("s3cret-ident-5f6a")
		key := os.Getenv("SOPS_AGE_KEY")
		t.Setenv("SOPS_AGE_KEY", "")
		keyFile := e.write("keys/age.txt", key+"\n")
		e.write("files/netrc.tmpl", "password {{ secret \"token\" }}\n")
		sp := e.spec(netrcSpec)
		if out, code := e.run("apply", "-s", sp); code == 0 {
			t.Fatalf("apply without a key: %d\n%s", code, out)
		}
		e.mustApply(sp, "--identity", keyFile)
		if e.read("~/.netrc") != "password s3cret-ident-5f6a\n" {
			t.Fatalf("--identity: %q", e.read("~/.netrc"))
		}
		e.write("config/msw/config.yaml", "---\nkind: \"config\"\nversion: 1\nsecrets:\n  sops_age_key_file: \""+keyFile+"\"\n")
		setSecret("s3cret-ident-7b8c")
		e.mustApply(sp, "--on-conflict", "overwrite")
		if e.read("~/.netrc") != "password s3cret-ident-7b8c\n" {
			t.Fatalf("secrets.sops_age_key_file: %q", e.read("~/.netrc"))
		}
	})
	t.Run("encrypted-layer", func(t *testing.T) {
		e := newAcc(t)
		isolateAge(t, e.env)
		id := newAgeKey(t)
		t.Setenv("SOPS_AGE_KEY", id.String())
		e.write(".sops.yaml", sopsRules(id.Recipient().String()))
		encryptLayer(t, filepath.Join(e.dir, "layers", "work.sops.yaml"), layer3(pkgs("corp-vpn")))
		if raw := e.read("layers/work.sops.yaml"); has(raw, "corp-vpn") {
			t.Fatalf("layer not encrypted:\n%s", raw)
		}
		sp := e.spec("include:\n  - \"layers/work.sops.yaml\"\n")
		if out, code := e.run("validate", "-s", sp); code != 0 {
			t.Fatalf("validate: %d\n%s", code, out)
		}
		e.mustApply(sp)
		if !e.apt.Has("corp-vpn") {
			t.Fatal("package from an encrypted layer not installed")
		}
	})
	t.Run("encrypted-spec", func(t *testing.T) {
		e := newAcc(t)
		isolateAge(t, e.env)
		id := newAgeKey(t)
		t.Setenv("SOPS_AGE_KEY", id.String())
		e.write(".sops.yaml", sopsRules(id.Recipient().String()))
		sp := encryptLayer(t, filepath.Join(e.dir, "debian.sops.yaml"), "---\nkind: \"spec\"\nversion: 1\n"+pkgs("htop"))
		e.mustApply(sp)
		if !e.apt.Has("htop") || e.read("debian.state.yaml") == "<missing>" {
			t.Fatalf("htop=%v state=%q", e.apt.Has("htop"), e.read("debian.state.yaml"))
		}
		e.converged(sp)
	})
}

func TestAcc3Files(t *testing.T) {
	t.Run("dir-symlink-template-on-change", func(t *testing.T) {
		e := newAcc(t)
		e.write("files/cfg/a.conf", "a\n")
		e.write("files/cfg/b.conf", "b\n")
		e.write("files/cfg/old.bak", "x\n")
		e.write("files/link", "l\n")
		e.write("files/t.tmpl", "user={{ .Vars.user }} host={{ .Facts.Hostname }} spec={{ .Facts.Spec }} env={{ .Env.MSW_T3 }}\n")
		t.Setenv("MSW_T3", "e3")
		sp := e.spec("vars:\n  user: \"alice\"\nfiles:\n  user:\n    files/cfg/:\n      dest: \"~/.config/app/\"\n      on_change: \"reload-app\"\n      ignore:\n        - \"*.bak\"\n" +
			"    files/link:\n      dest: \"~/.link\"\n      method: \"symlink\"\n    files/t.tmpl:\n      dest: \"~/.t\"\n      method: \"template\"\n")
		e.fake.Reset()
		e.mustApply(sp)
		if e.read("~/.config/app/a.conf") != "a\n" || e.read("~/.config/app/b.conf") != "b\n" || e.read("~/.config/app/old.bak") != "<missing>" {
			t.Fatal("directory source with ignore")
		}
		if l, err := os.Readlink(filepath.Join(e.home, ".link")); err != nil || l != filepath.Join(e.dir, "files", "link") {
			t.Fatalf("symlink: %q %v", l, err)
		}
		if got := e.read("~/.t"); got != "user=alice host=debian spec=debian env=e3\n" {
			t.Fatalf("template: %q", got)
		}
		if n := strings.Count(strings.Join(e.fake.Commands(), "\n"), "reload-app"); n != 1 {
			t.Fatalf("on_change ran %d times", n)
		}
		e.fake.Reset()
		e.mustApply(sp)
		e.write("files/cfg/b.conf", "b2\n")
		e.mustApply(sp)
		if n := strings.Count(strings.Join(e.fake.Commands(), "\n"), "reload-app"); n != 1 {
			t.Fatalf("on_change ran %d times over a no-op and one change", n)
		}
	})
	t.Run("takeover-blocked", func(t *testing.T) {
		e := newAcc(t)
		e.write("files/zshrc", "managed\n")
		e.write("~/.zshrc", "original\n")
		e.write("~/.zshrc.msw-orig", "older\n")
		sp := e.spec("files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
		if out, code := e.run("apply", "-s", sp); code != 3 || e.read("~/.zshrc") != "original\n" || e.read("~/.zshrc.msw-orig") != "older\n" {
			t.Fatalf("apply: %d\n%s", code, out)
		}
	})
	t.Run("dry-run", func(t *testing.T) {
		e := newAcc(t)
		e.write("files/zshrc", "managed\n")
		e.write("~/.zshrc", "original\n")
		sp := e.spec("files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n    greet:\n      dest: \"~/.greet\"\n      content: \"hi\\n\"\n")
		out := e.mustApply(sp, "--dry-run")
		if !has(out, "Dry run complete") || e.read("~/.zshrc") != "original\n" || e.read("~/.zshrc.msw-orig") != "<missing>" || e.read("~/.greet") != "<missing>" || e.read("debian.state.yaml") != "<missing>" {
			t.Fatalf("dry run changed files:\n%s", out)
		}
	})
}

func TestAcc3ConflictInteractiveResolve(t *testing.T) {
	setup := func(t *testing.T) (*acc, string) {
		e := newAcc(t)
		e.write("files/zshrc", "v1\n")
		sp := e.spec("files:\n  user:\n    files/zshrc: \"~/.zshrc\"\n")
		e.mustApply(sp)
		e.write("~/.zshrc", "live edit\n")
		e.write("files/zshrc", "v2\n")
		e.interactive()
		return e, sp
	}
	t.Run("pull", func(t *testing.T) {
		e, sp := setup(t)
		if out, code := e.runIn3("", "plan", "-s", sp); code != 0 || !has(out, "resolve") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
		out, code := e.runIn3("y\npull\n", "apply", "-s", sp)
		if code != 0 || !has(out, "overwrite/keep/diff/pull") || e.read("files/zshrc") != "live edit\n" || e.read("~/.zshrc") != "live edit\n" {
			t.Fatalf("pull: %d source=%q\n%s", code, e.read("files/zshrc"), out)
		}
		t.Setenv("MSW_AUTO", "1")
		e.converged(sp)
	})
	t.Run("overwrite", func(t *testing.T) {
		e, sp := setup(t)
		out, code := e.runIn3("y\noverwrite\n", "apply", "-s", sp)
		if code != 0 || e.read("~/.zshrc") != "v2\n" {
			t.Fatalf("overwrite: %d\n%s", code, out)
		}
	})
	t.Run("keep", func(t *testing.T) {
		e, sp := setup(t)
		out, code := e.runIn3("y\nkeep\n", "apply", "-s", sp)
		if code != 0 || e.read("~/.zshrc") != "live edit\n" || e.read("files/zshrc") != "v2\n" {
			t.Fatalf("keep: %d\n%s", code, out)
		}
	})
}

func TestAcc3Dconf(t *testing.T) {
	t.Run("no-session-bus", func(t *testing.T) {
		e := newAcc(t)
		e.facts.SessionBus = ""
		sp := e.spec("dconf:\n  /org/gnome/desktop/interface:\n    enable-animations: false\n" + pkgs("htop"))
		out, code := e.run("plan", "-s", sp)
		if code != 0 || !has(out, "skipped: dconf", "+ htop") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
	})
	t.Run("drop-restores", func(t *testing.T) {
		e := newAcc(t)
		d := testsys.NewDconf()
		d.Wire(e.fake)
		stub := filepath.Join(e.dir, "bin", "dconf")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MSW_BIN_DCONF", stub)
		t.Setenv("XDG_DATA_DIRS", filepath.Join(e.dir, "nodata"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(e.dir, "nodata"))
		t.Setenv("GSETTINGS_SCHEMA_DIR", "")
		e.facts.SessionBus = "unix:path=/run/user/1000/bus"
		run := func(args ...string) (string, int) {
			sys := e.system()
			sys.Runner = argv0Runner3{e.lin.Runner(e.fake), stub, "dconf"}
			var out, errb bytes.Buffer
			code := execute(context.Background(), sys, args, strings.NewReader(""), &out, &errb)
			return out.String() + errb.String(), code
		}
		const anim = "/org/gnome/desktop/interface/enable-animations"
		d.Set(anim, "true")
		sp := e.spec("dconf:\n  /org/gnome/desktop/interface:\n    enable-animations: false\n  /org/gnome/desktop/wm/keybindings:\n    switch-applications: []\n")
		if out, code := run("apply", "-s", sp); code != 0 || !has(out, "@as []") {
			t.Fatalf("apply: %d\n%s", code, out)
		}
		if v, _ := d.Get(anim); v != "false" {
			t.Fatalf("%s = %s", anim, v)
		}
		if out, code := run("plan", "-s", sp, "--detailed-exitcode"); code != 0 {
			t.Fatalf("re-plan: %d\n%s", code, out)
		}
		d.Set(anim, "'no'")
		if out, code := run("plan", "-s", sp); code != 0 || !has(out, "! "+anim) {
			t.Fatalf("wrong type is drift: %d\n%s", code, out)
		}
		if out, code := run("apply", "-s", e.spec("")); code != 0 {
			t.Fatalf("drop: %d\n%s", code, out)
		}
		if v, _ := d.Get(anim); v != "true" {
			t.Fatalf("%s after drop = %s, want the value before msw", anim, v)
		}
		if _, ok := d.Get("/org/gnome/desktop/wm/keybindings/switch-applications"); ok {
			t.Fatal("a key msw created was not reset")
		}
	})
	t.Run("extension-edge", func(t *testing.T) {
		e := newAcc(t)
		stub := filepath.Join(e.dir, "bin", "dconf")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MSW_BIN_DCONF", stub)
		e.facts.SessionBus = "unix:path=/run/user/1000/bus"
		sp := e.spec(pkgs("gnome-shell-extension-just-perfection") + "dconf:\n  /org/gnome/shell/extensions/just-perfection:\n    panel: false\n")
		out, code := e.run("graph", "-s", sp)
		if code != 0 || !has(out, "dconf:/org/gnome/shell/extensions/just-perfection/panel\n  └─ packages.system:gnome-shell-extension-just-perfection") {
			t.Fatalf("graph: %d\n%s", code, out)
		}
	})
}

func TestAcc3Config(t *testing.T) {
	t.Run("precedence", func(t *testing.T) {
		e := newAcc(t)
		e.write("msw.yaml", "---\nkind: \"config\"\nversion: 1\napply:\n  on_conflict: \"keep\"\nremoval:\n  max_collateral: 3\n")
		sp := e.spec("settings:\n  apply:\n    on_conflict: \"overwrite\"\n")
		get := func(args ...string) string {
			t.Helper()
			out, code := e.run(append([]string{"config", "get", "-s", sp}, args...)...)
			if code != 0 {
				t.Fatalf("config get %v: %d\n%s", args, code, out)
			}
			return out
		}
		if out := get("removal.max_collateral"); !has(out, "3\n", "repo") {
			t.Fatalf("repo config:\n%s", out)
		}
		if out := get("apply.on_conflict"); !has(out, "overwrite\n", "spec") {
			t.Fatalf("spec settings over repo config:\n%s", out)
		}
		t.Setenv("MSW_APPLY_ON_CONFLICT", "keep")
		if out := get("apply.on_conflict"); !has(out, "keep\n", "MSW_APPLY_ON_CONFLICT") {
			t.Fatalf("env over spec:\n%s", out)
		}
		if out := get("apply.on_conflict", "--on-conflict", "fail"); !has(out, "fail\n", "--on-conflict") {
			t.Fatalf("flag over env:\n%s", out)
		}
		if out, code := e.run("config", "show", "--origin", "-s", sp); code != 0 || !has(out, "max_collateral: 3  # repo", "output:", "# default") {
			t.Fatalf("config show --origin: %d\n%s", code, out)
		}
	})
	t.Run("scopes", func(t *testing.T) {
		e := newAcc(t)
		for _, body := range []string{
			"settings:\n  sources:\n    allow:\n      - \"github.com/x/*\"\n",
			"settings:\n  apply:\n    allow_collateral: true\n",
			"settings:\n  binaries:\n    sops: \"/usr/bin/true\"\n",
		} {
			if out, code := e.run("plan", "-s", e.spec(body)); code != 1 || !has(out, "not allowed") {
				t.Errorf("%q: %d\n%s", body, code, out)
			}
		}
		e.write("msw.yaml", "---\nkind: \"config\"\nversion: 1\nsources:\n  allow:\n    - \"github.com/x/*\"\n")
		if out, code := e.run("plan", "-s", e.spec("")); code != 1 || !has(out, "not allowed") {
			t.Fatalf("msw.yaml with sources.allow: %d\n%s", code, out)
		}
	})
	t.Run("path", func(t *testing.T) {
		e := newAcc(t)
		e.write("msw.yaml", "---\nkind: \"config\"\nversion: 1\n")
		sp := e.spec("")
		out, code := e.run("config", "path", "-s", sp)
		if code != 0 || !has(out, "user: "+filepath.Join(e.dir, "config", "msw", "config.yaml")+" (missing)", "repo: "+filepath.Join(e.dir, "msw.yaml"), "spec: debian.yaml") {
			t.Fatalf("config path: %d\n%s", code, out)
		}
	})
	t.Run("interactive", func(t *testing.T) {
		e := newAcc(t)
		t.Setenv("MSW_AUTO", "")
		sp := e.spec(pkgs("htop"))
		e.write("config/msw/config.yaml", "---\nkind: \"config\"\nversion: 1\ninteractive: \"always\"\n")
		if out, code := e.runIn3("n\n", "apply", "-s", sp); code != 0 || !has(out, "Apply 1 change? [y/N/s]", "Apply cancelled.") || e.apt.Has("htop") {
			t.Fatalf("interactive always: %d\n%s", code, out)
		}
		e.write("config/msw/config.yaml", "---\nkind: \"config\"\nversion: 1\ninteractive: \"never\"\n")
		if out, code := e.runIn3("n\n", "apply", "-s", sp); code != 0 || has(out, "[y/N/s]") || !e.apt.Has("htop") {
			t.Fatalf("interactive never: %d\n%s", code, out)
		}
	})
	t.Run("state-paths", func(t *testing.T) {
		e := newAcc(t)
		alt := filepath.Join(e.dir, "elsewhere", "laptop.state.yaml")
		e.write("config/msw/config.yaml", "---\nkind: \"config\"\nversion: 1\nstate_paths:\n  laptop: \""+alt+"\"\n")
		sp := e.spec("name: \"laptop\"\n" + pkgs("htop"))
		e.mustApply(sp)
		if e.read("debian.state.yaml") != "<missing>" || e.read("elsewhere/laptop.state.yaml") == "<missing>" {
			t.Fatal("state_paths.<spec name> ignored")
		}
		e.converged(sp)
	})
	t.Run("spec-discovery", func(t *testing.T) {
		e := newAcc(t)
		repo := filepath.Join(e.dir, "repo")
		e.write("repo/debian.yaml", "---\nkind: \"spec\"\nversion: 1\n"+pkgs("htop"))
		e.write("repo/work.yaml", "---\nkind: \"spec\"\nversion: 1\n"+pkgs("jq"))
		e.write("env.yaml", "---\nkind: \"spec\"\nversion: 1\n"+pkgs("tmux"))
		e.write("config/msw/config.yaml", "---\nkind: \"config\"\nversion: 1\nrepo: \""+repo+"\"\n")
		if out, code := e.run("plan"); code != 0 || !has(out, "+ htop") {
			t.Fatalf("<repo>/<hostname>.yaml: %d\n%s", code, out)
		}
		e.write("config/msw/config.yaml", "---\nkind: \"config\"\nversion: 1\nrepo: \""+repo+"\"\nspecs:\n  debian: \"work.yaml\"\n")
		if out, code := e.run("plan"); code != 0 || !has(out, "+ jq") {
			t.Fatalf("specs.<hostname>: %d\n%s", code, out)
		}
		t.Setenv("MSW_SPEC", filepath.Join(e.dir, "env.yaml"))
		if out, code := e.run("plan"); code != 0 || !has(out, "+ tmux") {
			t.Fatalf("MSW_SPEC: %d\n%s", code, out)
		}
		if out, code := e.run("plan", "-s", filepath.Join(repo, "debian.yaml")); code != 0 || !has(out, "+ htop") {
			t.Fatalf("-s: %d\n%s", code, out)
		}
	})
}

func TestAcc3Authoring(t *testing.T) {
	t.Run("fmt", func(t *testing.T) {
		e := newAcc(t)
		e.write("layers/a.yaml", "---\nkind: 'layer'\nversion: 1\n")
		sp := e.spec("include:\n  - \"layers/a.yaml\"\n# keep me\npackages:\n  system:\n    install:\n      - 'vim'\n      - \"htop\"\n")
		before := e.read("debian.yaml")
		if out, code := e.run("fmt", "--check", "-s", sp); code != 1 || e.read("debian.yaml") != before {
			t.Fatalf("fmt --check: %d\n%s", code, out)
		}
		if out, code := e.run("fmt", "--no-sort", "-s", sp); code != 0 {
			t.Fatalf("fmt --no-sort: %d\n%s", code, out)
		}
		if got := e.read("debian.yaml"); !has(got, "# keep me", "- \"vim\"\n      - \"htop\"") || e.read("layers/a.yaml") != "---\nkind: \"layer\"\nversion: 1\n" {
			t.Fatalf("after fmt --no-sort:\n%s\n%s", got, e.read("layers/a.yaml"))
		}
		if out, code := e.run("fmt", "-s", sp); code != 0 || !has(e.read("debian.yaml"), "- \"htop\"\n      - \"vim\"") {
			t.Fatalf("fmt: %d\n%s\n%s", code, out, e.read("debian.yaml"))
		}
		if out, code := e.run("fmt", "--check", "-s", sp); code != 0 {
			t.Fatalf("fmt --check after fmt: %d\n%s", code, out)
		}
	})
	t.Run("lint-enforce", func(t *testing.T) {
		e := newAcc(t)
		e.write(".yamllint", "---\nrules:\n  quoted-strings:\n    quote-type: \"double\"\n")
		e.write("msw.yaml", "---\nkind: \"config\"\nversion: 1\nlint:\n  enforce: \"error\"\n")
		sp := e.spec("packages:\n  system:\n    install:\n      - 'htop'\n")
		for _, cmd := range []string{"validate", "plan", "apply"} {
			if out, code := e.run(cmd, "-s", sp); code != 1 {
				t.Errorf("%s: %d\n%s", cmd, code, out)
			}
		}
		if e.apt.Has("htop") {
			t.Fatal("apply ran despite lint errors")
		}
		e.write("msw.yaml", "---\nkind: \"config\"\nversion: 1\nlint:\n  enforce: \"warn\"\n")
		if out, code := e.run("plan", "-s", sp); code != 0 || !has(out, "style problem") {
			t.Fatalf("warn: %d\n%s", code, out)
		}
	})
	t.Run("cycle", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec("packages:\n  system:\n    install:\n      - name: \"a1\"\n        requires:\n          - \"packages.system:a2\"\n      - name: \"a2\"\n        requires:\n          - \"packages.system:a1\"\n")
		if out, code := e.run("validate", "-s", sp); code != 1 || !has(out, "cycle") {
			t.Fatalf("validate: %d\n%s", code, out)
		}
	})
	t.Run("requires-map", func(t *testing.T) {
		e := newAcc(t)
		sp := e.spec("requires:\n  \"packages.system:h*\":\n    - \"packages.system:jq\"\n" + pkgs("htop", "jq"))
		out, code := e.run("graph", "-s", sp)
		if code != 0 || !has(out, "packages.system:htop\n  └─ packages.system:jq  (requires (packages.system:h*))") {
			t.Fatalf("graph: %d\n%s", code, out)
		}
		sp = e.spec("requires:\n  \"packages.system:h*\":\n    - \"packages.system:nope\"\n" + pkgs("htop"))
		if out, code := e.run("plan", "-s", sp); code != 1 || !has(out, "packages.system:htop requires packages.system:nope", "hint:") {
			t.Fatalf("plan: %d\n%s", code, out)
		}
	})
	t.Run("selectors-refresh-graph", func(t *testing.T) {
		e := newAcc(t)
		e.apt.Available["htop"] = []string{"3.3.0-1"}
		e.apt.Available["vim"] = []string{"9.1-1"}
		sp := e.spec(keydChain + "    - \"vim\"\n")
		sp = e.spec(strings.Replace(keydChain, "      - \"htop\"\n", "      - \"htop\"\n      - \"vim\"\n", 1))
		e.mustApply(sp)
		e.apt.Installed["htop"].Version = "3.4.0-1"
		e.apt.Installed["vim"].Version = "9.2-1"
		if out, code := e.run("refresh", "-s", sp, "packages.system:htop"); code != 0 {
			t.Fatalf("refresh: %d\n%s", code, out)
		}
		if out, _ := e.run("state", "show", "-s", sp, "packages.system:htop"); !has(out, "3.4.0-1") {
			t.Fatalf("htop not refreshed:\n%s", out)
		}
		if out, _ := e.run("state", "show", "-s", sp, "packages.system:vim"); !has(out, "9.1-1") {
			t.Fatalf("vim refreshed without being selected:\n%s", out)
		}
		out, code := e.run("graph", "-s", sp, "services:keyd")
		if code != 0 || !has(out, "services:keyd", "packages.system:keyd") || hasAny3(out, "htop", "vim") {
			t.Fatalf("graph: %d\n%s", code, out)
		}
		if out, code := e.run("graph", "-s", sp, "--dot"); code != 0 || !has(out, "digraph msw {", `"services:keyd" -> "packages.system:keyd"`) {
			t.Fatalf("graph --dot: %d\n%s", code, out)
		}
	})
}

type argv0Runner3 struct {
	next     runner.Runner
	from, to string
}

func (r argv0Runner3) Run(ctx context.Context, c runner.Cmd) (runner.Output, error) {
	if len(c.Argv) > 0 && c.Argv[0] == r.from {
		c.Argv = append([]string{r.to}, c.Argv[1:]...)
	}
	return r.next.Run(ctx, c)
}

func TestAcc3BootstrapInstallsOnlyManagersAndRemotes(t *testing.T) {
	e := newAcc(t)
	sp := e.spec(pkgs("htop") + "  flatpak:\n    init: true\n    install:\n      - \"org.gnome.Calculator\"\n")
	out, code := e.run("bootstrap", "-s", sp)
	if code != 0 || !e.apt.Has("flatpak") || e.apt.Has("htop") || len(e.fp.Apps) != 0 {
		t.Fatalf("bootstrap: %d flatpak=%v htop=%v apps=%d\n%s", code, e.apt.Has("flatpak"), e.apt.Has("htop"), len(e.fp.Apps), out)
	}
	if _, ok := e.fp.Remote("system", "flathub"); !ok {
		t.Fatalf("flathub remote missing\n%s", out)
	}
}

func TestAcc3FlatpakRemotesEnabledAndForgotten(t *testing.T) {
	e := newAcc(t)
	e.fp.Remotes["system"]["corp"] = "https://flatpak.example.com/repo"
	e.fp.Disabled["system/corp"] = true
	sp := e.spec("packages:\n  flatpak:\n    remotes:\n      corp:\n        url: \"https://flatpak.example.com/repo\"\n")
	e.mustApply(sp)
	if e.fp.Disabled["system/corp"] {
		t.Fatal("disabled remote not enabled")
	}
	e.mustApply(e.spec(""))
	if _, ok := e.fp.Remote("system", "corp"); !ok {
		t.Fatal("dropping a remote deleted it")
	}
}

func TestAcc3FlatpakInitAloneInstallsFlatpakAndFlathub(t *testing.T) {
	e := newAcc(t)
	sp := e.spec("packages:\n  flatpak:\n    init: true\n")
	out := e.mustApply(sp)
	if _, ok := e.fp.Remote("system", "flathub"); !ok || !e.apt.Has("flatpak") {
		t.Fatalf("flatpak=%v remotes=%v\n%s", e.apt.Has("flatpak"), e.fp.Remotes, out)
	}
}

func TestAcc3Brew(t *testing.T) {
	e := newAcc(t)
	stub := filepath.Join(e.dir, "bin", "brew")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MSW_BIN_BREW", stub)
	b := testsys.NewBrew(stub)
	b.Wire(e.fake)
	b.CatalogFormulae["neovim"] = "0.10.0"
	b.CatalogFormulae["hashicorp/tap/terraform-ls"] = "0.34.0"
	b.CatalogFormulae["jq"] = "1.7"
	b.Formulae["jq"] = &testsys.BrewFormula{Version: "1.7"}
	sp := e.spec("packages:\n  brew:\n    taps:\n      - \"hashicorp/tap\"\n    install:\n      - \"hashicorp/tap/terraform-ls\"\n      - name: \"neovim\"\n        hold: true\n      - \"jq\"\n")
	e.mustApply(sp)
	if !b.HasFormula("hashicorp/tap/terraform-ls") || !b.Formula("neovim").Pinned || !b.Formula("jq").OnRequest || !b.HasTap("hashicorp/tap") {
		t.Fatalf("brew: %+v taps=%v", b.Formulae, b.Taps)
	}
	for _, c := range e.fake.Calls {
		if c.Argv[0] == stub && c.Sudo {
			t.Fatalf("brew ran through sudo: %s", c)
		}
	}
	e.converged(sp)
	e.mustApply(e.spec(""))
	if len(b.Formulae) != 0 || b.HasTap("hashicorp/tap") {
		t.Fatalf("after drop: %v taps=%v", b.Formulae, b.Taps)
	}
}

func TestAcc3SettingsValuesAreInterpolated(t *testing.T) {
	e := newAcc(t)
	e.apt.Installed["gnome-core"] = &testsys.AptPkg{Version: "1"}
	sp := e.spec("vars:\n  keep: \"gnome-core\"\nsettings:\n  removal:\n    protected:\n      - \"${keep}\"\npackages:\n  system:\n    remove:\n      - \"gnome-core\"\n")
	if out, code := e.run("apply", "-s", sp); code != 3 || !e.apt.Has("gnome-core") {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if out, code := e.run("validate", "-s", e.spec("settings:\n  removal:\n    protected:\n      - \"${nope}\"\n")); code != 1 || !has(out, "unknown variable ${nope}") {
		t.Fatalf("validate: %d\n%s", code, out)
	}
}

func TestAcc3ImportAcrossManagersPlansAdoptOnly(t *testing.T) {
	e := newAcc(t)
	stub := filepath.Join(e.dir, "bin", "brew")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MSW_BIN_BREW", stub)
	b := testsys.NewBrew(stub)
	b.Wire(e.fake)
	b.Taps["hashicorp/tap"] = true
	b.Formulae["hashicorp/tap/terraform-ls"] = &testsys.BrewFormula{Version: "0.34", OnRequest: true}
	b.Formulae["neovim"] = &testsys.BrewFormula{Version: "0.10", OnRequest: true, Pinned: true, Deps: []string{"libuv"}}
	b.Formulae["libuv"] = &testsys.BrewFormula{Version: "1.48"}
	b.Casks["firefox"] = &testsys.BrewCask{Version: "130"}
	e.fp.Apps = append(e.fp.Apps, &testsys.FlatpakApp{ID: "org.gnome.Calculator", Scope: "system", Origin: "flathub", Branch: "stable"})
	e.fp.Remotes["system"]["flathub"] = "https://dl.flathub.org/repo/"
	e.apt.Installed["flatpak"] = &testsys.AptPkg{Version: "1.16"}
	e.apt.Installed["htop"] = &testsys.AptPkg{Version: "3.3.0-1"}
	out, code := e.run("import", "-s", e.spec(""), "-o", filepath.Join(e.dir, "imported.yaml"))
	if imp := e.read("imported.yaml"); code != 0 || !has(imp, "\"hashicorp/tap\"", "\"firefox\"", "name: \"neovim\"\n        hold: true", "\"org.gnome.Calculator\"", "\"htop\"") || has(imp, "libuv") {
		t.Fatalf("import: %d\n%s\n%s", code, out, imp)
	}
	sp := e.spec("include:\n  - \"imported.yaml\"\n")
	if out, code := e.run("plan", "-s", sp); code != 0 || !has(out, "Plan: 0 to create, 0 to change, 0 to remove, 8 to adopt.") {
		t.Fatalf("plan after import: %d\n%s", code, out)
	}
}

func TestAcc3RemovingAGroupsProviderIsBlocked(t *testing.T) {
	e := newAcc(t)
	users := "users:\n  - name: \"tester\"\n    groups:\n      - \"keyd\"\n"
	e.mustApply(e.spec(pkgs("keyd") + users))
	if out, code := e.run("apply", "-s", e.spec(users)); code != 3 || !e.apt.Has("keyd") {
		t.Fatalf("apply: %d\n%s", code, out)
	}
}

func TestAcc3RemovingAServicesProviderIsBlocked(t *testing.T) {
	e := newAcc(t)
	svc := "services:\n  keyd:\n    enabled: true\n    running: true\n"
	e.mustApply(e.spec(pkgs("keyd") + svc))
	if out, code := e.run("apply", "-s", e.spec(svc)); code != 3 || !e.apt.Has("keyd") {
		t.Fatalf("apply: %d\n%s", code, out)
	}
}
