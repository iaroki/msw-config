package files_test

import (
	"testing"

	"msw/internal/modules/files"
)

func TestDefaultSource(t *testing.T) {
	for dest, want := range map[string]string{
		"~/.zshrc":                           "files/zshrc",
		"~/.config/alacritty/alacritty.toml": "files/alacritty/alacritty.toml",
		"~/.ssh/config":                      "files/ssh/config",
		"~/bin/tool":                         "files/bin/tool",
		"/etc/keyd/default.conf":             "files/etc/keyd/default.conf",
	} {
		if got := files.DefaultSource(dest); got != want {
			t.Errorf("%s: %s, want %s", dest, got, want)
		}
	}
	for p, want := range map[string]bool{"~/.ssh/id_ed25519": true, "~/.config/gh/token.yml": true, "~/.zshrc": false} {
		if files.LooksSensitive(p) != want {
			t.Errorf("LooksSensitive(%s) != %v", p, want)
		}
	}
}
