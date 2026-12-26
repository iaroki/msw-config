package pkgsystem

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestCompareDeb(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0", "1.0", 0},
		{"1.0", "1.1", -1},
		{"1.0-1", "1.0-2", -1},
		{"1:0.9", "1.0", 1},
		{"1.0~rc1", "1.0", -1},
		{"1.0+b1", "1.0", 1},
		{"2.30-1ubuntu1", "2.30-1", 1},
		{"1.9.8-1", "1.10.0-1", -1},
		{"0:1.2", "1.2", 0},
		{"1.0a", "1.0", 1},
		{"1.0~~", "1.0~", -1},
	}
	for _, c := range cases {
		if got := CompareDeb(c.a, c.b); got != c.want {
			t.Errorf("CompareDeb(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := CompareDeb(c.b, c.a); got != -c.want {
			t.Errorf("CompareDeb(%q, %q) = %d, want %d", c.b, c.a, got, -c.want)
		}
	}
}

func TestCompareRPM(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0-1.fc40", "1.0-1.fc40", 0},
		{"1.0-1.fc40", "1.0-2.fc40", -1},
		{"1:1.0-1", "2.0-1", 1},
		{"1.0~rc1-1", "1.0-1", -1},
		{"1.0^git1-1", "1.0-1", 1},
		{"1.10-1", "1.9-1", 1},
		{"1.0a-1", "1.0-1", 1},
	}
	for _, c := range cases {
		if got := CompareRPM(c.a, c.b); got != c.want {
			t.Errorf("CompareRPM(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestMatchVersion(t *testing.T) {
	cases := []struct {
		pat, v string
		want   bool
	}{
		{"1.9.*", "1.9.8-1", true},
		{"1.9.*", "1.10.0-1", false},
		{"1.9.8-1", "1.9.8-1", true},
		{"1.9.8-1", "1:1.9.8-1", true},
		{"1:1.9.8-1", "1.9.8-1", false},
	}
	for _, c := range cases {
		if got := MatchVersion(c.pat, c.v); got != c.want {
			t.Errorf("MatchVersion(%q, %q) = %v, want %v", c.pat, c.v, got, c.want)
		}
	}
}

func TestParsers(t *testing.T) {
	dpkg := "vim\tii \t2:9.1.0-1\tno\toptional\nbase-files\tii \t13.5\tyes\trequired\nold\trc \t1.0\tno\toptional\n"
	got := ParseDpkgQuery([]byte(dpkg))
	if len(got) != 2 || got["vim"].Version != "2:9.1.0-1" || !got["base-files"].Essential || got["base-files"].Priority != "required" {
		t.Fatalf("dpkg: %+v", got)
	}
	rpm := "htop\t3.3.0-3.fc40\ngpg-pubkey\t1-1\nkernel\t6.8.1-300.fc40\nkernel\t6.9.0-200.fc40\n"
	r := ParseRPMQuery([]byte(rpm))
	if len(r) != 2 || r["kernel"].Version != "6.9.0-200.fc40" {
		t.Fatalf("rpm: %+v", r)
	}
	lock4 := "Last metadata expiration check: 0:01:02 ago on Mon 01 Jan 2026.\n# Added lock on Mon\nterraform-0:1.9.8-1.*\npython3-dnf-plugin-versionlock-0:4.9.0-1.fc40.*\n!badpkg-0:1.0-1.*\n"
	if n := ParseVersionlock([]byte(lock4)); !reflect.DeepEqual(n, []string{"terraform", "python3-dnf-plugin-versionlock"}) {
		t.Fatalf("dnf4 lock (excludes are not locks): %v", n)
	}
	lock5 := "# Added by 'versionlock add' command on 2024-05-01\nPackage name: terraform\nevr = 1.9.8-1\narch = x86_64\n\nPackage name: kernel-core\nevr = 6.9.0-200.fc40\n"
	if n := ParseVersionlock([]byte(lock5)); !reflect.DeepEqual(n, []string{"terraform", "kernel-core"}) {
		t.Fatalf("dnf5 lock: %v", n)
	}
	sim := "Remv vim [2:9.1.0-1]\nPurg vim-runtime [2:9.1.0-1]\nInst foo\n"
	if p := ParseAptSimulate([]byte(sim)); len(p) != 2 || p[1].Name != "vim-runtime" {
		t.Fatalf("apt simulate: %+v", p)
	}
	tx4 := `================================================================================
 Package          Architecture   Version            Repository             Size
================================================================================
Removing:
 htop             x86_64         3.3.0-3.fc40       @updates              491 k
Removing dependent packages:
 htop-extra       x86_64         1.0-1.fc40         @updates               10 k
Removing unused dependencies:
 hwloc-libs       x86_64         2.10.0-3.fc40      @fedora               2.8 M

Transaction Summary
================================================================================
Remove  2 Packages
`
	if p := ParseDnfTransaction([]byte(tx4)); len(p) != 2 || p[1].Name != "htop-extra" || p[0].Version != "3.3.0-3.fc40" {
		t.Fatalf("dnf4 tx: %+v", p)
	}
	tx5 := `Package                Arch   Version         Repository      Size
Removing:
 htop                  x86_64 3.3.0-3.fc40    updates      491.4 KiB
Removing unused dependencies:
 hwloc-libs            x86_64 2.10.0-3.fc40   fedora        2.8 MiB

Transaction Summary:
 Removing:          2 packages
`
	if p := ParseDnfTransaction([]byte(tx5)); len(p) != 1 || p[0].Name != "htop" {
		t.Fatalf("dnf5 tx: %+v", p)
	}
	wrapped := `Removing:
 texlive-collection-latexrecommended
                          noarch   11:svn65512-69.fc39   @fedora      0
 htop                     x86_64   3.3.0-3.fc40          @updates   491 k

Transaction Summary
`
	want := []Pkg{{Name: "texlive-collection-latexrecommended", Version: "11:svn65512-69.fc39"}, {Name: "htop", Version: "3.3.0-3.fc40"}}
	if p := ParseDnfTransaction([]byte(wrapped)); !reflect.DeepEqual(p, want) {
		t.Fatalf("dnf4 wrapped tx: %+v", p)
	}
	groups := `Removing:
 gcc                      x86_64   14.2.1-3.fc41         @fedora     104 M
Removing Groups:
 C Development Tools and Libraries
Removing Environment Groups:
 Fedora Workstation Edition
`
	if p := ParseDnfTransaction([]byte(groups)); len(p) != 1 || p[0].Name != "gcc" {
		t.Fatalf("group rows read as packages: %+v", p)
	}
}

func TestParseGroups(t *testing.T) {
	dnf4 := "Installed Environment Groups:\n   Fedora Workstation (workstation-product-environment)\nInstalled Groups:\n   Development Tools (development-tools)\n   Fonts (fonts) [en]\n"
	dnf5 := "ID                   Name                Installed\ndevelopment-tools    Development Tools         yes\nc-development        C Development Tools and Libraries yes\n"
	for _, out := range []string{dnf4, dnf5} {
		g := ParseGroups([]byte(out), false)
		if !g["development-tools"] || !g["development tools"] || g["installed groups:"] || g["id"] {
			t.Fatalf("groups from %q: %v", out, g)
		}
	}
	if g := ParseGroups([]byte(dnf4), false); !g["fonts"] || !g["^workstation-product-environment"] || !g["^fedora workstation"] || g["workstation-product-environment"] {
		t.Fatalf("dnf4 groups: %v", g)
	}
	if g := ParseGroups([]byte(dnf5), false); !g["c-development"] || !g["c development tools and libraries"] {
		t.Fatalf("dnf5 groups: %v", g)
	}
	env5 := "ID                              Name               Installed\nworkstation-product-environment Fedora Workstation yes\n"
	if g := ParseGroups([]byte(env5), true); !g["^workstation-product-environment"] || !g["^fedora workstation"] || g["workstation-product-environment"] {
		t.Fatalf("dnf5 environments: %v", g)
	}
}

func TestParseProtected(t *testing.T) {
	dnf5 := "Failed to resolve the transaction:\nProblem: The operation would result in removing the following protected packages: sudo\n"
	dnf4 := "Error: \n Problem: The operation would result in removing the following protected packages: systemd, dnf\n"
	for out, want := range map[string][]string{dnf5: {"sudo"}, dnf4: {"systemd", "dnf"}, "Removing:\n htop x86_64 1.0 @updates 1 k\n": nil} {
		if got := ParseProtected([]byte(out)); !reflect.DeepEqual(got, want) {
			t.Errorf("ParseProtected(%q) = %v, want %v", out, got, want)
		}
	}
}

func TestParseDependencies(t *testing.T) {
	out := "ii \tvim\toptional\t, vim-common (= 2:9.1), libc6 (>= 2.34) | libc6-alt, \nii \tvim-common\toptional\t, , \nrc \told\toptional\t, gone, \nii \tbase-files\trequired\t, , \n"
	needed, prio := ParseDependencies([]byte(out))
	if !needed["vim-common"] || !needed["libc6"] || !needed["libc6-alt"] || needed["vim"] || needed["gone"] {
		t.Fatalf("needed: %v", needed)
	}
	if prio["base-files"] != "required" || prio["old"] != "" {
		t.Fatalf("prio: %v", prio)
	}
}

func TestListsAge(t *testing.T) {
	dir := t.TempDir()
	if listsAge(dir) < 24*time.Hour {
		t.Fatal("empty lists dir counts as fresh")
	}
	index := filepath.Join(dir, "deb.debian.org_debian_dists_trixie_main_binary-amd64_Packages.lz4")
	if err := os.WriteFile(index, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// apt stamps an index with the server's Last-Modified, which can be weeks old on a stable release.
	old := time.Now().Add(-30 * 24 * time.Hour) // 30d
	if err := os.Chtimes(index, old, old); err != nil {
		t.Fatal(err)
	}
	if listsAge(dir) > time.Minute {
		t.Fatal("an index stored just now counts as stale")
	}
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if listsAge(dir) < 24*time.Hour {
		t.Fatal("lists untouched for 30 days count as fresh")
	}
	if listsAge(filepath.Join(dir, "missing")) < 24*time.Hour {
		t.Fatal("a missing lists dir counts as fresh")
	}
}

func TestParseProvides(t *testing.T) {
	out := "ii \tmawk\tawk\nii \tvim-nox\tvim, editor (= 1), gvim:any\nrc \told\tpager\n"
	got := ParseProvides([]byte(out), []string{"awk", "editor", "gvim", "pager", "nano"})
	want := map[string]string{"awk": "mawk", "editor": "vim-nox", "gvim": "vim-nox"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
