package facts

import (
	"errors"
	"slices"
	"testing"
)

func TestLinux(t *testing.T) {
	cases := []struct {
		osRelease, desktop, path string
		want                     Facts
	}{
		{"ID=debian\nVERSION_ID=\"13\"\nVERSION_CODENAME=trixie\n", "GNOME", "", Facts{Distro: "debian", Version: "13", Codename: "trixie", Desktop: "gnome", SystemPM: "apt"}},
		{"ID=ubuntu\nID_LIKE=debian\n", "ubuntu:GNOME", "", Facts{Distro: "ubuntu", IDLike: []string{"debian"}, Desktop: "gnome", SystemPM: "apt"}},
		{"# comment\nID=\"fedora\"\nVERSION_ID=41\n", "KDE", "dnf5", Facts{Distro: "fedora", Version: "41", Desktop: "kde", SystemPM: "dnf5"}},
		{"ID=rocky\nID_LIKE=\"rhel centos fedora\"\n", "", "", Facts{Distro: "rocky", IDLike: []string{"rhel", "centos", "fedora"}, SystemPM: "dnf"}},
		{"ID=arch\n", "", "", Facts{Distro: "arch"}},
	}
	for _, c := range cases {
		d := detector{
			readFile: func(p string) ([]byte, error) {
				if p == "/etc/os-release" {
					return []byte(c.osRelease), nil
				}
				return nil, errors.New("absent")
			},
			lookPath: func(n string) (string, error) {
				if n == c.path {
					return "/usr/bin/" + n, nil
				}
				return "", errors.New("absent")
			},
			env: func(k string) string {
				if k == "XDG_CURRENT_DESKTOP" {
					return c.desktop
				}
				return ""
			},
		}
		var f Facts
		d.linux(&f)
		if f.Distro != c.want.Distro || f.Version != c.want.Version || f.Codename != c.want.Codename || f.Desktop != c.want.Desktop || f.SystemPM != c.want.SystemPM || !slices.Equal(f.IDLike, c.want.IDLike) {
			t.Errorf("%q: got %+v, want %+v", c.osRelease, f, c.want)
		}
	}
}

func TestValueAndCandidates(t *testing.T) {
	f := Facts{OS: "darwin", Distro: "macos", Arch: "386", UID: 501, WSL: false}
	for name, want := range map[string]string{"os": "darwin", "deb_arch": "i386", "uid": "501", "wsl": "false"} {
		if got, ok := f.Value(name); !ok || got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
	if _, ok := f.Value("nope"); ok {
		t.Error("unknown fact must not resolve")
	}
	if got := f.DistroCandidates(); len(got) < 2 || got[0] != "macos" || got[1] != "darwin" {
		t.Errorf("candidates: %v", got)
	}
}
