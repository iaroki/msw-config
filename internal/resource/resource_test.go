package resource

import "testing"

func TestSelectors(t *testing.T) {
	cases := []struct {
		sel  string
		addr string
		want bool
	}{
		{"packages", "packages.system:vim", true},
		{"packages", "packages.brew.tap:homebrew/core", true},
		{"packages.brew", "packages.brew.tap:x/y", true},
		{"packages.sys", "packages.system:vim", false},
		{"packages.system:vim", "packages.system:vim", true},
		{"packages.system:vim", "packages.system:vim-runtime", false},
		{"dconf:/org/gnome/desktop/wm/*", "dconf:/org/gnome/desktop/wm/keybindings/close", true},
		{"dconf:/org/gnome/shell/extensions/*", "dconf:/org/gnome/desktop/interface/x", false},
		{"services:k?yd", "services:keyd", true},
		{"packages.system:li[a-c]*", "packages.system:libvirt", true},
		{"packages.system:li[!a-c]*", "packages.system:libvirt", false},
		{"packages.system:lib.*", "packages.system:libvirt", false},
		{"packages:vim", "packages.system:vim", false},
	}
	for _, c := range cases {
		s := MustSelector(c.sel)
		a, err := ParseAddress(c.addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Match(a); got != c.want {
			t.Errorf("%s ~ %s = %v, want %v", c.sel, c.addr, got, c.want)
		}
	}
	for _, bad := range []string{"dconf:", ":vim", "", "  ", "packages.system:li[a"} {
		if _, err := ParseSelector(bad); err == nil {
			t.Errorf("%q must fail", bad)
		}
	}
	if !MustSelector("packages").IsModule() || MustSelector("packages.system:vim").IsModule() || MustSelector("dconf:/org/*").IsModule() {
		t.Error("IsModule")
	}
	if ss := (Selectors{MustSelector("packages.system:vim")}); !ss.MatchModule("packages.system") || ss.MatchModule("services") {
		t.Error("MatchModule")
	}
	ss, err := ParseSelectors([]string{"dconf, services,", "packages.brew"})
	if err != nil || len(ss) != 3 || ss[1].Raw != "services" {
		t.Fatalf("comma split: %v %v", ss, err)
	}
}
