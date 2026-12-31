package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stubDconf(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	mark := filepath.Join(dir, "watched")
	stub := writeTestFile(t, filepath.Join(dir, "dconf"), `#!/bin/sh
case "$1" in
dump)
  if [ -f '`+mark+`' ]; then printf '[/]\nclock-show-weekday=true\nwindow-width=900\n'
  else printf '[/]\nclock-show-weekday=false\ncursor-size=24\nwindow-width=800\n'; fi ;;
watch)
  printf '/org/gnome/desktop/interface/clock-show-weekday\n  true\n\n'
  touch '`+mark+`' ;;
esac
`)
	if err := os.Chmod(stub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MSW_BIN_DCONF", stub)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent")
}

func TestRecordDconfStdout(t *testing.T) {
	e := newEnv(t)
	stubDconf(t)
	out, code := e.run("record", "dconf", "/org/gnome/desktop/interface", "--duration", "5s")
	if code != 0 {
		t.Fatalf("record: %s", out)
	}
	for _, want := range []string{
		"recorded /org/gnome/desktop/interface/clock-show-weekday: true",
		"kind: \"layer\"\nversion: 1\ndconf:\n  /org/gnome/desktop/interface:\n    clock-show-weekday: true\n",
		"# Reset to their defaults while recording; remove them from your spec:\n#   /org/gnome/desktop/interface/cursor-size\n",
		"Left out 1 changes to window state",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "window-width:") {
		t.Errorf("ignored key recorded:\n%s", out)
	}
}

func TestRecordDconfInto(t *testing.T) {
	e := newEnv(t)
	stubDconf(t)
	layer := writeTestFile(t, filepath.Join(e.dir, "gnome.yaml"), "---\nkind: \"layer\"\nversion: 1\n# GNOME\ndconf:\n  /org/gnome/desktop/interface:\n    cursor-size: 24  # big\n    gtk-theme: \"Adwaita\"\n")
	out, code := e.run("record", "dconf", "/org/gnome/desktop/interface", "--into", layer, "--all")
	if code != 0 || !strings.Contains(out, "Updated "+layer+": 2 set, 1 removed.") {
		t.Fatalf("record --into: %d\n%s", code, out)
	}
	got := readTestFile(t, layer)
	want := "---\nkind: \"layer\"\nversion: 1\n# GNOME\ndconf:\n  /org/gnome/desktop/interface:\n    gtk-theme: \"Adwaita\"\n    clock-show-weekday: true\n    window-width: 900\n"
	if got != want {
		t.Fatalf("layer:\n%s", got)
	}
	sops := writeTestFile(t, filepath.Join(e.dir, "s.sops.yaml"), "---\nkind: \"layer\"\nversion: 1\nsops:\n  mac: \"ENC[AES256_GCM,data:x,iv:y,tag:z,type:str]\"\n  version: \"3.9.0\"\n")
	if out, code := e.run("record", "dconf", "--into", sops); code == 0 || !strings.Contains(out, "SOPS-encrypted") {
		t.Fatalf("sops: %s", out)
	}
}
