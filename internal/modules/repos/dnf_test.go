package repos

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"msw/internal/keys"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/spec"
)

const hcRepo = "/etc/yum.repos.d/msw-hashicorp.repo"

func TestDnfStructuredImportsKeyFirst(t *testing.T) {
	h := newHarness(t, fedora5)
	key, fp := newKey(t)
	srv := keyServer(t, map[string][]byte{"/gpg": key})
	h.spec.Repos.Dnf = map[string]spec.DnfRepo{"hashicorp": {
		Name:           "HashiCorp Stable",
		Baseurl:        "https://rpm.releases.hashicorp.com/fedora/$releasever/$basearch/stable",
		Gpgkey:         srv.URL + "/gpg",
		KeyFingerprint: fp,
	}}
	cs := h.apply()
	if got := summary(cs); got != "create repos.dnf:hashicorp [create: repo file + rpm key import]" {
		t.Fatalf("plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(),
		regexp.MustCompile(`^sudo rpm --import \S+/msw-repos-[^/]+/msw-hashicorp\.asc$`),
		installRe("0644", h.root, hcRepo),
		"sudo dnf5 makecache --repo hashicorp")
	want := "[hashicorp]\nname=HashiCorp Stable\nbaseurl=https://rpm.releases.hashicorp.com/fedora/$releasever/$basearch/stable\nenabled=1\ngpgcheck=1\ngpgkey=" + srv.URL + "/gpg\n"
	if got := h.read(hcRepo); got != want {
		t.Fatalf("repo file:\n%s", got)
	}
	if len(h.sys.Imported) != 1 {
		t.Fatalf("imports: %d", len(h.sys.Imported))
	}
	el, err := keys.Parse(h.sys.Imported[0])
	if err != nil || keys.Verify(el, fp) != nil || !strings.HasPrefix(string(h.sys.Imported[0]), "-----BEGIN PGP PUBLIC KEY BLOCK-----") {
		t.Fatalf("imported key: %v", err)
	}
	st := h.state[resource.Addr(Dnf, "hashicorp")]
	if st.String("file") != hcRepo || st.String("id") != "hashicorp" || st.String("sha256") != sha256Hex([]byte(want)) || st.String("key_fingerprint") != fp {
		t.Fatalf("state: %v", st)
	}
	if h.rt.Shared(SharedChanged) != true {
		t.Fatal("repos.changed not set")
	}
	h.noChanges()

	h.spec.Repos.Dnf = nil
	cs = h.apply()
	if got := summary(cs); got != "delete repos.dnf:hashicorp [delete: repo file]" {
		t.Fatalf("delete plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(), "sudo rm -f "+filepath.Join(h.root, hcRepo))
	if h.exists(hcRepo) || len(h.state) != 0 {
		t.Fatal("not removed")
	}
}

func TestDnfWrongFingerprintFails(t *testing.T) {
	h := newHarness(t, fedora4)
	key, _ := newKey(t)
	_, other := newKey(t)
	srv := keyServer(t, map[string][]byte{"/gpg": key})
	h.spec.Repos.Dnf = map[string]spec.DnfRepo{"hashicorp": {Baseurl: "https://rpm.example.org/stable", Gpgkey: srv.URL + "/gpg", KeyFingerprint: other}}
	_, results := h.applyResults()
	if len(results) != 1 || results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "not found") {
		t.Fatalf("results: %+v", results)
	}
	if m := h.fake.Mutations(); len(m) > 0 || h.exists(hcRepo) {
		t.Fatalf("mutations: %v", m)
	}
}

func TestDnfAuthAndInlineSource(t *testing.T) {
	const pw = "rpm-s3cret"
	h := newHarness(t, fedora4)
	src := "[corp]\nname=Corp\nbaseurl=https://repo.example.corp/fedora/$releasever\ngpgcheck=1\n\n[corp-debuginfo]\nname=Corp debug\nbaseurl=https://repo.example.corp/debug\nenabled=0\n"
	h.spec.Repos.Dnf = map[string]spec.DnfRepo{
		"corp":    {Source: src, Auth: &spec.RepoAuth{Login: "deploy", Password: pw}},
		"private": {Baseurl: "https://rpm.example.org/private", Auth: &spec.RepoAuth{Login: "bot", Password: pw}},
	}
	cs := h.apply()
	if got := summary(cs); got != "create repos.dnf:corp [create: repo file]; create repos.dnf:private [create: repo file]" {
		t.Fatalf("plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(),
		installRe("0600", h.root, "/etc/yum.repos.d/msw-corp.repo"), "sudo dnf makecache --repo corp",
		installRe("0600", h.root, "/etc/yum.repos.d/msw-private.repo"), "sudo dnf makecache --repo private")
	wantCorp := "[corp]\nname=Corp\nbaseurl=https://repo.example.corp/fedora/$releasever\ngpgcheck=1\nusername=deploy\npassword=" + pw + "\n\n[corp-debuginfo]\nname=Corp debug\nbaseurl=https://repo.example.corp/debug\nenabled=0\n"
	if got := h.read("/etc/yum.repos.d/msw-corp.repo"); got != wantCorp {
		t.Fatalf("corp:\n%s", got)
	}
	wantPrivate := "[private]\nname=private\nbaseurl=https://rpm.example.org/private\nenabled=1\nusername=bot\npassword=" + pw + "\n"
	if got := h.read("/etc/yum.repos.d/msw-private.repo"); got != wantPrivate {
		t.Fatalf("private:\n%s", got)
	}
	for _, n := range []string{"corp", "private"} {
		if m := h.mode("/etc/yum.repos.d/msw-" + n + ".repo"); m != 0o600 {
			t.Fatalf("%s mode %04o", n, m)
		}
		st := h.state[resource.Addr(Dnf, n)]
		if st.String("sha256") != "" || !strings.HasPrefix(st.String("hmac"), "hmac-sha256:") {
			t.Fatalf("%s state: %v", n, st)
		}
	}
	noSecret(t, pw, cs, h.state, h.fake.Commands())
	h.noChanges()
}

func TestDnfInlineGpgkeyFromSource(t *testing.T) {
	h := newHarness(t, fedora5)
	key, fp := newKey(t)
	if err := os.MkdirAll(filepath.Join(h.root, "etc/pki/rpm-gpg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.root, "etc/pki/rpm-gpg/corp.asc"), key, 0o644); err != nil {
		t.Fatal(err)
	}
	src := "[corp]\nname=Corp\nbaseurl=https://repo.example.corp/fedora\ngpgcheck=1\ngpgkey=file:///etc/pki/rpm-gpg/corp.asc\n"
	h.spec.Repos.Dnf = map[string]spec.DnfRepo{"corp": {Source: src, KeyFingerprint: fp}}
	h.apply()
	if len(h.sys.Imported) != 1 || h.read("/etc/yum.repos.d/msw-corp.repo") != src {
		t.Fatalf("imports %d", len(h.sys.Imported))
	}
	h.spec.Repos.Dnf = map[string]spec.DnfRepo{"corp": {Source: "[corp]\nbaseurl=https://x\ngpgkey=https://x/$releasever/key\n", KeyFingerprint: fp}}
	_, results := h.applyResults()
	if results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "dnf variables") {
		t.Fatalf("results: %+v", results)
	}
}

func TestCoprDnf4(t *testing.T) {
	const file = "/etc/yum.repos.d/_copr:copr.fedorainfracloud.org:atim:starship.repo"
	h := newHarness(t, fedora4)
	h.spec.Repos.Copr = []string{"atim/starship"}
	_, ds, err := h.tryPlan()
	if err != nil {
		t.Fatal(err)
	}
	want := modules.Injection{Addr: resource.Addr("packages.system", "dnf-plugins-core"), From: resource.Addr(Copr, "atim/starship"), Reason: "dnf copr needs dnf-plugins-core"}
	if len(ds.Injections) != 1 || ds.Injections[0] != want {
		t.Fatalf("injections: %+v", ds.Injections)
	}

	cs := h.apply()
	if got := summary(cs); got != "create repos.copr:atim/starship [create: dnf copr enable]" {
		t.Fatalf("plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(), "sudo dnf copr enable -y atim/starship")
	if !h.exists(file) || h.rt.Shared(SharedChanged) != true {
		t.Fatal("copr not enabled")
	}
	h.noChanges()

	// dnf copr disable leaves the file with enabled=0.
	if err := os.WriteFile(filepath.Join(h.root, file), []byte("[copr:copr.fedorainfracloud.org:atim:starship]\nenabled=0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cs = h.apply()
	if got := summary(cs); got != "update repos.copr:atim/starship [update: copr repo is disabled]" {
		t.Fatalf("disabled plan: %s", got)
	}
	h.noChanges()

	h.spec.Repos.Copr = nil
	cs = h.apply()
	if got := summary(cs); got != "delete repos.copr:atim/starship [delete: dnf copr remove]" {
		t.Fatalf("delete plan: %s", got)
	}
	matchCmds(t, h.fake.Mutations(), "sudo dnf copr remove -y atim/starship")
	if h.exists(file) || len(h.state) != 0 {
		t.Fatal("copr not removed")
	}
}

func TestCoprDnf5NoPluginInjection(t *testing.T) {
	h := newHarness(t, fedora5)
	h.spec.Repos.Copr = []string{"@kdesig/kde", "atim/starship"}
	_, ds, err := h.tryPlan()
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Injections) != 0 {
		t.Fatalf("injections: %+v", ds.Injections)
	}
	h.apply()
	matchCmds(t, h.fake.Mutations(), "sudo dnf5 copr enable -y @kdesig/kde", "sudo dnf5 copr enable -y atim/starship")
	if !h.exists("/etc/yum.repos.d/_copr:copr.fedorainfracloud.org:group_kdesig:kde.repo") {
		t.Fatal("group copr file missing")
	}
	h.noChanges()
	// A project whose owner ends like another must not match its file.
	h.spec.Repos.Copr = []string{"@kdesig/kde", "atim/starship", "im/starship"}
	if got := summary(h.plan()); got != "create repos.copr:im/starship [create: dnf copr enable]" {
		t.Fatalf("plan: %s", got)
	}
}

func TestEnableRestoresPrevious(t *testing.T) {
	for _, tc := range []struct {
		fx         string
		on, off    string
		injections int
	}{
		{"dnf5", "sudo dnf5 config-manager setopt fedora-cisco-openh264.enabled=1", "sudo dnf5 config-manager setopt fedora-cisco-openh264.enabled=0", 0},
		{"dnf", "sudo dnf config-manager --set-enabled fedora-cisco-openh264", "sudo dnf config-manager --set-disabled fedora-cisco-openh264", 2},
	} {
		t.Run(tc.fx, func(t *testing.T) {
			fx := fedora5
			if tc.fx == "dnf" {
				fx = fedora4
			}
			h := newHarness(t, fx)
			h.sys.Known["fedora"] = true
			h.sys.Known["fedora-cisco-openh264"] = false
			h.spec.Repos.Enable = []string{"fedora", "fedora-cisco-openh264"}
			_, ds, err := h.tryPlan()
			if err != nil {
				t.Fatal(err)
			}
			if len(ds.Injections) != tc.injections {
				t.Fatalf("injections: %+v", ds.Injections)
			}
			cs := h.apply()
			if got := summary(cs); got != "adopt repos.enable:fedora [adopt: already enabled]; create repos.enable:fedora-cisco-openh264 [enable: "+strings.TrimPrefix(tc.on, "sudo ")+"]" {
				t.Fatalf("plan: %s", got)
			}
			matchCmds(t, h.fake.Mutations(), tc.on)
			if !h.sys.Enabled("fedora-cisco-openh264") {
				t.Fatal("not enabled")
			}
			if st := h.state[resource.Addr(Enable, "fedora")]; st.Bool("previous") != true || st.Bool("enabled") != true {
				t.Fatalf("fedora state: %v", st)
			}
			if st := h.state[resource.Addr(Enable, "fedora-cisco-openh264")]; st.Bool("previous") != false || st.Bool("enabled") != true {
				t.Fatalf("openh264 state: %v", st)
			}
			h.noChanges()

			h.spec.Repos.Enable = nil
			cs = h.apply()
			if got := summary(cs); got != "forget repos.enable:fedora [forget: was enabled before msw; stays enabled]; delete repos.enable:fedora-cisco-openh264 [disable: restore previous: disabled]" {
				t.Fatalf("remove plan: %s", got)
			}
			matchCmds(t, h.fake.Mutations(), tc.off)
			if h.sys.Enabled("fedora-cisco-openh264") || !h.sys.Enabled("fedora") || len(h.state) != 0 {
				t.Fatalf("restore: state %v", h.state)
			}
		})
	}
}

func TestEnableDriftReenables(t *testing.T) {
	h := newHarness(t, fedora5)
	h.sys.Known["rpmfusion-free"] = false
	h.spec.Repos.Enable = []string{"rpmfusion-free"}
	h.apply()
	h.sys.Known["rpmfusion-free"] = false
	cs := h.apply()
	if got := summary(cs); got != "recreate repos.enable:rpmfusion-free [enable: drift: disabled on system]" {
		t.Fatalf("plan: %s", got)
	}
	if st := h.state[resource.Addr(Enable, "rpmfusion-free")]; st.Bool("previous") {
		t.Fatalf("previous lost: %v", st)
	}
}

func TestOtherBackendSkipped(t *testing.T) {
	h := newHarness(t, debian)
	h.spec.Repos = spec.Repos{
		Dnf:    map[string]spec.DnfRepo{"hashicorp": {Baseurl: "https://rpm.example.org"}},
		Copr:   []string{"atim/starship"},
		Enable: []string{"fedora-cisco-openh264"},
	}
	cs, ds, err := h.tryPlan()
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Resources) != 0 || len(cs) != 0 || len(h.fake.Calls) != 0 {
		t.Fatalf("desired on apt: %d", len(ds.Resources))
	}
	want := []string{"repos.dnf skipped: this system uses apt", "repos.copr skipped: this system uses apt", "repos.enable skipped: this system uses apt"}
	if got := h.rt.Notices(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("notices: %v", got)
	}

	h = newHarness(t, fedora5)
	h.spec.Repos.Apt = map[string]spec.AptRepo{"hashicorp": {URIs: "https://apt.example.org", Suites: "trixie"}}
	if _, ds, _ = h.tryPlan(); len(ds.Resources) != 0 || h.rt.Notices()[0] != "repos.apt skipped: this system uses dnf5" {
		t.Fatalf("apt on dnf: %d %v", len(ds.Resources), h.rt.Notices())
	}
}

func TestSupportedAndNames(t *testing.T) {
	m := New()
	for _, tc := range []struct {
		os, pm string
		ok     bool
	}{{"linux", "apt", true}, {"linux", "dnf", true}, {"linux", "dnf5", true}, {"linux", "", false}, {"darwin", "", false}} {
		rt := &modules.Runtime{}
		rt.Facts.OS, rt.Facts.SystemPM = tc.os, tc.pm
		if ok, _ := m.Supported(rt); ok != tc.ok {
			t.Errorf("%s/%s: %v", tc.os, tc.pm, ok)
		}
	}
	h := newHarness(t, debian)
	h.spec.Repos.Apt = map[string]spec.AptRepo{"../evil": {URIs: "https://x", Suites: "y"}}
	if _, _, err := h.tryPlan(); err == nil {
		t.Fatal("path traversal name accepted")
	}
	h = newHarness(t, fedora5)
	h.spec.Repos.Enable = []string{"--all"}
	if _, _, err := h.tryPlan(); err == nil {
		t.Fatal("option-like repo id accepted")
	}
}

func TestParseRepolist(t *testing.T) {
	out := "repo id                     repo name\nfedora                      Fedora 42 - x86_64\nupdates                     Fedora 42 - x86_64 - Updates\n"
	got := parseRepolist([]byte(out))
	if len(got) != 2 || !got["fedora"] || !got["updates"] {
		t.Fatalf("%v", got)
	}
}
