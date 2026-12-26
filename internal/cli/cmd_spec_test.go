package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSpecNewAndList(t *testing.T) {
	e := newEnv(t)
	writeTestFile(t, filepath.Join(e.dir, "config", "msw", "config.yaml"), "---\nkind: \"config\"\nversion: 1\nrepo: \""+e.dir+"\"\n")
	e.spec("match:\n  os: \"darwin\"\n")
	out, code := e.run("spec", "new", "laptop")
	path := filepath.Join(e.dir, "laptop.yaml")
	if code != 0 || !strings.Contains(out, "Created "+path) {
		t.Fatalf("spec new: %d\n%s", code, out)
	}
	sp := readTestFile(t, path)
	for _, want := range []string{"kind: \"spec\"", "name: \"laptop\"", "match:\n  os: \"linux\"\n  distro: \"debian\"\n", "#   - \"layers/base.yaml\"\ninclude: []\n"} {
		if !strings.Contains(sp, want) {
			t.Fatalf("scaffold lacks %q:\n%s", want, sp)
		}
	}
	yamllintFiles(t, repoYamllint, path)
	if out, code := e.run("validate", "-s", path); code != 0 {
		t.Fatalf("validate new spec: %d\n%s", code, out)
	}
	if out, code := e.run("spec", "new", "laptop"); code != 1 || !strings.Contains(out, "already exists") {
		t.Fatalf("spec new twice: %d\n%s", code, out)
	}
	out, code = e.run("spec", "list")
	if code != 0 {
		t.Fatalf("spec list: %d\n%s", code, out)
	}
	lines := strings.Split(out, "\n")
	find := func(file string) string {
		for _, l := range lines {
			if strings.Contains(l, file) {
				return strings.Join(strings.Fields(l), " ")
			}
		}
		t.Fatalf("spec list lacks %s:\n%s", file, out)
		return ""
	}
	if l := find("laptop.yaml"); l != "laptop.yaml laptop os=linux, distro=debian yes" {
		t.Fatalf("laptop row %q", l)
	}
	if l := find("debian.yaml"); l != "* debian.yaml debian os=darwin no" {
		t.Fatalf("debian row %q", l)
	}
}

func TestSpecTree(t *testing.T) {
	e := newEnv(t)
	writeTestFile(t, filepath.Join(e.dir, "layers", "common.yaml"), "---\nkind: \"layer\"\nversion: 1\n")
	writeTestFile(t, filepath.Join(e.dir, "layers", "a.yaml"), "---\nkind: \"layer\"\nversion: 1\ninclude:\n  - \"common.yaml\"\n")
	writeTestFile(t, filepath.Join(e.dir, "layers", "b.yaml"), "---\nkind: \"layer\"\nversion: 1\ninclude:\n  - \"common.yaml\"\n")
	writeTestFile(t, filepath.Join(e.dir, "layers", "gnome.yaml"), "---\nkind: \"layer\"\nversion: 1\n")
	writeTestFile(t, filepath.Join(e.dir, "layers", "mac.yaml"), "---\nkind: \"layer\"\nversion: 1\nwhen:\n  os: \"darwin\"\n")
	sp := e.spec("match:\n  os: \"linux\"\ninclude:\n  - \"layers/a.yaml\"\n  - \"layers/b.yaml\"\n  - path: \"layers/gnome.yaml\"\n    when: { desktop: \"gnome\" }\n  - \"layers/mac.yaml\"\n")
	out, code := e.run("spec", "tree", "-s", sp)
	want := "debian.yaml  [match: os=linux]\n" +
		"├── layers/a.yaml\n" +
		"│   └── layers/common.yaml\n" +
		"├── layers/b.yaml\n" +
		"│   └── layers/common.yaml  (diamond: already included above)\n" +
		"├── layers/gnome.yaml  [when: desktop=gnome]  (skipped)\n" +
		"└── layers/mac.yaml  [layer when: os=darwin]  (skipped)\n"
	if code != 0 || out != want {
		t.Fatalf("spec tree: %d\n%s\nwant:\n%s", code, out, want)
	}
}

func TestSpecEditUsesEditor(t *testing.T) {
	e := newEnv(t)
	sp := e.spec("")
	script := writeTestFile(t, filepath.Join(e.dir, "editor.sh"), "#!/bin/sh\necho \"# touched\" >> \"$1\"\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", script)
	if out, code := e.run("spec", "edit", sp); code != 0 {
		t.Fatalf("spec edit: %d\n%s", code, out)
	}
	if !strings.HasSuffix(readTestFile(t, sp), "# touched\n") {
		t.Fatal("editor did not run on the spec")
	}
}
