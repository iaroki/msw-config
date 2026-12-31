//go:build integration

package integration

import (
	"strings"
	"testing"
)

func TestScriptCreatesAndUndo(t *testing.T) {
	b := newBox(t)
	b.spec("scripts:\n  setup:\n    run: \"echo run >> ~/runs && touch ~/done\"\n    creates: \"~/done\"\n    undo: \"rm -f ~/done\"\n")
	b.mustApply()
	b.mustApply()
	if got := b.sh("cat ~/runs"); got != "run\n" {
		t.Fatalf("script must run once, runs = %q", got)
	}
	b.sh("rm ~/done")
	if out, code := b.msw("check"); code != 2 || !strings.Contains(out, "setup") {
		t.Fatalf("missing creates must be drift: %d\n%s", code, out)
	}
	b.mustApply()
	if got := b.sh("cat ~/runs"); got != "run\nrun\n" {
		t.Fatalf("script must re-run, runs = %q", got)
	}
	b.spec("")
	b.mustApply()
	if got := b.sh("ls ~/done 2>/dev/null || echo gone"); got != "gone\n" {
		t.Fatalf("undo did not run: %q", got)
	}
}

func TestGitCloneFromBareRepo(t *testing.T) {
	b := newBox(t)
	b.sh(`git config --global user.email t@example.com && git config --global user.name t &&
git init -q --bare -b main ~/origin.git && git clone -q ~/origin.git ~/work && cd ~/work &&
echo 1 > a && git add a && git commit -qm 1 && git tag v1 &&
echo 2 > a && git commit -qam 2 && git tag v2 && git push -q origin main --tags`)
	b.spec("git:\n  ~/clone:\n    repo: \"file:///home/tester/origin.git\"\n    ref: \"v1\"\n")
	b.mustApply()
	if got := b.sh("cat ~/clone/a"); got != "1\n" {
		t.Fatalf("v1 not checked out: %q", got)
	}
	b.spec("git:\n  ~/clone:\n    repo: \"file:///home/tester/origin.git\"\n    ref: \"v2\"\n")
	b.mustApply()
	if got := b.sh("cat ~/clone/a"); got != "2\n" {
		t.Fatalf("v2 not checked out: %q", got)
	}
	b.sh("echo local > ~/clone/a")
	if out, code := b.msw("plan"); code != 0 || strings.Contains(out, "blocked") {
		t.Fatalf("a dirty clone at its pin needs no change: %d\n%s", code, out)
	}
	b.spec("")
	b.mustApply()
	if got := b.sh("ls -d ~/clone"); got != "/home/tester/clone\n" {
		t.Fatalf("a dirty clone must be kept: %q", got)
	}
	b.sh("cd ~/clone && git checkout -q a")
	b.spec("git:\n  ~/clone2: \"file:///home/tester/origin.git\"\n")
	b.mustApply()
	b.spec("")
	b.mustApply()
	if got := b.sh("ls -d ~/clone2 2>/dev/null || echo gone"); got != "gone\n" {
		t.Fatalf("a clean clone msw made must be deleted: %q", got)
	}
}

func TestEditSystemIniFile(t *testing.T) {
	b := newBox(t)
	original := "# managed by the distro\n[main]\ngpgcheck=1\n"
	b.root("bash", "-c", "printf '"+strings.ReplaceAll(original, "\n", "\\n")+"' > /etc/msw-itest.conf && chmod 0640 /etc/msw-itest.conf")
	b.spec("edits:\n  /etc/msw-itest.conf:\n    format: \"ini\"\n    set:\n      main:\n        gpgcheck: 0\n        max_parallel_downloads: 10\n")
	b.mustApply()
	got, _ := b.root("bash", "-c", "cat /etc/msw-itest.conf; stat -c '%a %U' /etc/msw-itest.conf")
	if got != "# managed by the distro\n[main]\ngpgcheck=0\nmax_parallel_downloads=10\n640 root\n" {
		t.Fatalf("edited file:\n%s", got)
	}
	b.spec("")
	b.mustApply()
	got, _ = b.root("cat", "/etc/msw-itest.conf")
	if got != original {
		t.Fatalf("restore:\n%s", got)
	}
}

func TestApplyThenRollback(t *testing.T) {
	b := newBox(t)
	b.write("files/motd", "v1\n")
	b.spec(pkgs("htop") + "files:\n  user:\n    files/motd: \"~/.motd\"\n")
	b.mustApply()
	b.write("files/motd", "v2\n")
	b.spec(pkgs("htop", "tree") + "files:\n  user:\n    files/motd: \"~/.motd\"\n")
	b.mustApply()
	out, code := b.msw("generations")
	if code != 0 || !strings.Contains(out, "   2  ") {
		t.Fatalf("generations: %d\n%s", code, out)
	}
	out, code = b.msw("rollback", "-y")
	if code != 0 {
		t.Fatalf("rollback: %d\n%s", code, out)
	}
	if b.installed("tree") || b.sh("cat ~/.motd") != "v1\n" {
		t.Fatalf("rollback did not restore generation 1:\n%s", out)
	}
	b.mustApply()
	if !b.installed("tree") || b.sh("cat ~/.motd") != "v2\n" {
		t.Fatal("apply after rollback did not return to the spec")
	}
}
