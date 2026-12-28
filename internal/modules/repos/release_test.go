package repos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/keys"
	"msw/internal/modules"
	"msw/internal/modules/pkgsystem"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/testsys"
)

var fedora45 = facts.Facts{OS: "linux", Distro: "fedora", Version: "45", Arch: "x86_64", Hostname: "fedora", User: "tester", Home: "/home/tester", SystemPM: "dnf5", MachineID: "sha256:m"}

type fedoraBox struct {
	t     *testing.T
	dir   string
	sys   *testsys.Fedora
	fake  *runner.Fake
	store *state.Store
	srv   *httptest.Server
	// fp are the fingerprints of the free and nonfree signing keys.
	fp    map[string]string
	mopts modules.Options
}

func signingKey(t *testing.T) *openpgp.Entity {
	t.Helper()
	e, err := openpgp.NewEntity("RPM Fusion test", "", "rpmfusion@example.com", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func repoFile(ids ...string) string {
	var b strings.Builder
	for _, id := range ids {
		b.WriteString("[" + id + "]\nname=" + id + "\nmetalink=https://mirrors.example.com/metalink?repo=" + id + "\nenabled=1\n\n[" + id + "-debuginfo]\nenabled=0\n\n")
	}
	return b.String()
}

// newFedoraBox is a fresh Fedora 45 Workstation: ffmpeg-free and the free Intel driver installed, RPM Fusion not set up.
func newFedoraBox(t *testing.T) *fedoraBox {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	b := &fedoraBox{t: t, dir: dir, sys: testsys.NewFedora(root), fake: &runner.Fake{}, fp: map[string]string{}}
	b.sys.Wire(b.fake)
	b.store = &state.Store{Path: filepath.Join(dir, "fedora.state.yaml")}
	files := map[string][]byte{}
	cpio := map[string][]byte{}
	for _, kind := range []string{"free", "nonfree"} {
		key := signingKey(t)
		b.fp[kind] = keys.Fingerprints(openpgp.EntityList{key})[0]
		pub, err := keys.Armor(openpgp.EntityList{key})
		if err != nil {
			t.Fatal(err)
		}
		cpio["etc/pki/rpm-gpg/RPM-GPG-KEY-rpmfusion-"+kind+"-fedora-2020"] = pub
		pkg := "rpmfusion-" + kind + "-release"
		data, err := testsys.RPM{Name: pkg, Payload: []byte(kind + " payload"), Signer: key}.Build()
		if err != nil {
			t.Fatal(err)
		}
		files["/"+kind+"/fedora/"+pkg+"-45.noarch.rpm"] = data
		b.sys.Releases[pkg+"-45.noarch.rpm"] = testsys.ReleaseRPM{Package: pkg, RepoFiles: map[string]string{
			"/usr/share/dnf5/repos.d/rpmfusion-" + kind + ".repo":         repoFile("rpmfusion-" + kind),
			"/usr/share/dnf5/repos.d/rpmfusion-" + kind + "-updates.repo": repoFile("rpmfusion-" + kind + "-updates"),
		}}
	}
	b.sys.CPIO = testsys.CPIO(cpio)
	b.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(b.srv.Close)

	s := b.sys
	for _, n := range []string{"ffmpeg-free", "libavcodec-free", "libva-intel-media-driver", "sudo", "gnome-shell"} {
		s.Installed[n] = "1.0-1.fc45"
		s.From[n] = "fedora"
	}
	s.Repos["fedora"], s.Repos["updates"] = true, true
	for _, n := range []string{"ffmpeg-free", "libavcodec-free", "libva-intel-media-driver", "@multimedia", "PackageKit-gstreamer-plugin", "htop"} {
		s.Offer[n] = ""
	}
	s.Offer["ffmpeg"] = "rpmfusion-free"
	s.Offer["intel-media-driver"] = "rpmfusion-nonfree"
	s.Conflicts["ffmpeg"] = []string{"ffmpeg-free", "libavcodec-free"}
	s.Conflicts["intel-media-driver"] = []string{"libva-intel-media-driver"}
	s.Requires["rpmfusion-nonfree-release"] = []string{"rpmfusion-free-release"}
	s.Provides["ffmpeg"] = "ffmpeg-free"
	s.Hidden["multimedia"] = true
	return b
}

func (b *fedoraBox) target(fpFree string) string {
	return `repos:
  release:
    rpmfusion-free:
      package: "rpmfusion-free-release"
      url: "` + b.srv.URL + `/free/fedora/rpmfusion-free-release-${facts.version}.noarch.rpm"
      key_fingerprint: "` + fpFree + `"
    rpmfusion-nonfree:
      package: "rpmfusion-nonfree-release"
      url: "` + b.srv.URL + `/nonfree/fedora/rpmfusion-nonfree-release-${facts.version}.noarch.rpm"
      key_fingerprint: "` + b.fp["nonfree"] + `"
packages:
  system:
    install:
      - name: "ffmpeg"
        replaces:
          - "ffmpeg-free"
          - "lib*-free"
        requires:
          - "repos.release:rpmfusion-free"
      - name: "intel-media-driver"
        replaces:
          - "libva-intel-media-driver"
        requires:
          - "repos.release:rpmfusion-nonfree"
      - name: "@multimedia"
        weak_deps: false
        exclude_packages:
          - "PackageKit-gstreamer-plugin"
          - "libva-intel-media-driver"
        requires:
          - "packages.system:ffmpeg"
          - "packages.system:intel-media-driver"
`
}

func (b *fedoraBox) spec(body string) {
	b.t.Helper()
	if err := os.WriteFile(filepath.Join(b.dir, "fedora.yaml"), []byte("---\nkind: \"spec\"\nversion: 1\n"+body), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

func (b *fedoraBox) plan() (*engine.Engine, *engine.Plan, error) {
	b.t.Helper()
	s, err := spec.Load(context.Background(), filepath.Join(b.dir, "fedora.yaml"), spec.Options{Facts: fedora45})
	if err != nil {
		b.t.Fatal(err)
	}
	if is := spec.Validate(s, fedora45); is.HasErrors() {
		b.t.Fatal(is.Err())
	}
	cfg, err := config.Resolve(nil, func(string) string { return "" }, nil, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	st, err := b.store.Load("fedora.yaml")
	if err != nil {
		b.t.Fatal(err)
	}
	rt := &modules.Runtime{Facts: fedora45, Spec: s, Config: &cfg.Config, Run: b.fake, State: st, HTTP: b.srv.Client(), Opts: b.mopts}
	e := &engine.Engine{RT: rt, Modules: []modules.Module{pkgsystem.New(), &Mod{Root: b.sys.Root}}, State: st}
	p, err := e.Plan(context.Background())
	return e, p, err
}

func (b *fedoraBox) mustPlan() *engine.Plan {
	b.t.Helper()
	_, p, err := b.plan()
	if err != nil {
		b.t.Fatal(err)
	}
	return p
}

func (b *fedoraBox) apply() (*engine.Plan, *engine.Report, error) {
	b.t.Helper()
	e, p, err := b.plan()
	if err != nil {
		b.t.Fatal(err)
	}
	b.fake.Reset()
	rep, err := e.Apply(context.Background(), p, b.store, nil, nil)
	if err == nil {
		err = rep.Err()
	}
	return p, rep, err
}

func (b *fedoraBox) mustApply() *engine.Plan {
	b.t.Helper()
	p, _, err := b.apply()
	if err != nil {
		b.t.Fatal(err)
	}
	return p
}

func planLines(p *engine.Plan) string {
	var parts []string
	for _, c := range p.Pending() {
		s := string(c.Action) + " " + c.Addr.String() + " [" + c.Label + ": " + c.Detail + "]"
		if c.Blocked != "" {
			s += " blocked: " + c.Blocked
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "\n")
}

// mutations drops the temp dir from download paths.
func (b *fedoraBox) mutations() []string {
	var out []string
	for _, m := range b.fake.Mutations() {
		f := strings.Fields(m)
		for i, a := range f {
			if strings.Contains(a, "/msw-release-") {
				f[i] = "<tmp>/" + filepath.Base(a)
			}
		}
		out = append(out, strings.Join(f, " "))
	}
	return out
}

func TestReleaseFreshFedora(t *testing.T) {
	b := newFedoraBox(t)
	b.spec(b.target(b.fp["free"]))
	p := b.mustPlan()
	want := []string{
		"create repos.release:rpmfusion-free [install: rpmfusion-free-release, signed by key ..." + b.fp["free"][24:] + "]",
		"create repos.release:rpmfusion-nonfree [install: rpmfusion-nonfree-release, signed by key ..." + b.fp["nonfree"][24:] + "]",
		"create packages.system:@multimedia [install: ]",
		"update packages.system:ffmpeg [swap: replaces ffmpeg-free, resolved after repo setup]",
		"update packages.system:intel-media-driver [swap: replaces libva-intel-media-driver, resolved after repo setup]",
	}
	if got := planLines(p); got != strings.Join(want, "\n") {
		t.Fatalf("plan:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	if m := b.fake.Mutations(); len(m) != 0 {
		t.Fatalf("plan mutated: %v", m)
	}

	b.mustApply()
	wantCmds := []string{
		"sudo rpm --import <tmp>/msw-rpmfusion-free.asc",
		"sudo dnf5 install -y -q <tmp>/rpmfusion-free-release-45.noarch.rpm",
		"sudo dnf5 makecache --repo rpmfusion-free --repo rpmfusion-free-updates",
		"sudo rpm --import <tmp>/msw-rpmfusion-nonfree.asc",
		"sudo dnf5 install -y -q <tmp>/rpmfusion-nonfree-release-45.noarch.rpm",
		"sudo dnf5 makecache --repo rpmfusion-nonfree --repo rpmfusion-nonfree-updates",
		"sudo dnf5 makecache -q",
		"sudo dnf5 swap -y -q --setopt=clean_requirements_on_remove=0 --allowerasing ffmpeg-free ffmpeg",
		"sudo dnf5 swap -y -q --setopt=clean_requirements_on_remove=0 --allowerasing libva-intel-media-driver intel-media-driver",
		"sudo dnf5 install -y -q --setopt=install_weak_deps=False --exclude=PackageKit-gstreamer-plugin --exclude=libva-intel-media-driver @multimedia",
	}
	if got := b.mutations(); !slices.Equal(got, wantCmds) {
		t.Fatalf("mutations:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(wantCmds, "\n  "))
	}
	s := b.sys
	for _, n := range []string{"ffmpeg-free", "libavcodec-free", "libva-intel-media-driver", "PackageKit-gstreamer-plugin"} {
		if _, ok := s.Installed[n]; ok {
			t.Errorf("%s still installed", n)
		}
	}
	if _, ok := s.Installed["ffmpeg"]; !ok || !s.Groups["multimedia"] || s.Imported != 2 {
		t.Fatalf("installed %v groups %v imported %d", s.Installed, s.Groups, s.Imported)
	}
	if p := b.mustPlan(); p.HasChanges() {
		t.Fatalf("second plan:\n%s", planLines(p))
	}
	st, err := b.store.Load("fedora.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := st.Get(resource.Addr(Release, "rpmfusion-free")); a.String("repos") != "rpmfusion-free,rpmfusion-free-updates" || a.String("package") != "rpmfusion-free-release" {
		t.Fatalf("release state: %v", a)
	}
}

// handInstall sets up RPM Fusion the manual way, through the fake's own dnf.
func (b *fedoraBox) handInstall(files ...string) {
	b.t.Helper()
	for _, f := range files {
		if _, err := b.fake.Run(context.Background(), runner.Cmd{Argv: []string{"dnf5", "install", "-y", "/downloads/" + f}}); err != nil {
			b.t.Fatal(err)
		}
	}
}

func TestReleaseConfiguredByHandAdopts(t *testing.T) {
	b := newFedoraBox(t)
	b.handInstall("rpmfusion-free-release-45.noarch.rpm", "rpmfusion-nonfree-release-45.noarch.rpm")
	for old, n := range map[string]string{"ffmpeg-free": "ffmpeg", "libva-intel-media-driver": "intel-media-driver"} {
		if _, err := b.fake.Run(context.Background(), runner.Cmd{Argv: []string{"dnf5", "swap", "-y", "--allowerasing", old, n}}); err != nil {
			t.Fatal(err)
		}
	}
	b.sys.Groups["multimedia"] = true
	b.spec(b.target(b.fp["free"]))
	p := b.mustPlan()
	for _, c := range p.Pending() {
		if c.Action != resource.Adopt {
			t.Fatalf("plan:\n%s", planLines(p))
		}
	}
	b.mustApply()
	if m := b.fake.Mutations(); len(m) != 0 {
		t.Fatalf("adoption ran transactions: %v", m)
	}
	if p := b.mustPlan(); p.HasChanges() {
		t.Fatalf("second plan:\n%s", planLines(p))
	}
}

func TestReleaseWrongFingerprintStopsBeforeInstall(t *testing.T) {
	for name, c := range map[string]struct{ fp, want string }{
		"key not shipped":    {"0123456789ABCDEF0123456789ABCDEF01234567", "no key with fingerprint 0123456789ABCDEF0123456789ABCDEF01234567"},
		"another repo's key": {"", "signature check against"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newFedoraBox(t)
			fp := c.fp
			if fp == "" {
				fp = b.fp["nonfree"]
			}
			b.spec(b.target(fp))
			_, rep, err := b.apply()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("apply: %v", err)
			}
			for _, m := range b.mutations() {
				if strings.Contains(m, "rpmfusion-free") || strings.Contains(m, "ffmpeg") {
					t.Fatalf("ran %q after a failed key check", m)
				}
			}
			if _, ok := b.sys.Installed["rpmfusion-free-release"]; ok {
				t.Fatal("release package installed")
			}
			skipped := false
			for _, r := range rep.Results {
				if r.Addr == resource.Addr("packages.system", "ffmpeg") && strings.Contains(r.Skipped, "dependency failed") {
					skipped = true
				}
			}
			if !skipped {
				t.Fatalf("ffmpeg not skipped: %+v", rep.Results)
			}
		})
	}
}

func TestReleaseDisabledRepoRepaired(t *testing.T) {
	b := newFedoraBox(t)
	b.handInstall("rpmfusion-free-release-45.noarch.rpm")
	b.sys.Repos["rpmfusion-free"] = false
	b.spec(b.target(b.fp["free"]))
	p := b.mustPlan()
	c := p.ByAddr[resource.Addr(Release, "rpmfusion-free")]
	if c.Action != resource.Update || c.Label != "adopt+enable" || c.Detail != "repair: enable rpmfusion-free" {
		t.Fatalf("release: %s %q %q", c.Action, c.Label, c.Detail)
	}
	if c := p.ByAddr[resource.Addr("packages.system", "ffmpeg")]; !slices.Contains(c.Deferred, "replacement simulated after repo setup") {
		t.Fatalf("ffmpeg: %q deferred=%v blocked=%q", c.Detail, c.Deferred, c.Blocked)
	}
	b.mustApply()
	m := b.mutations()
	enable, swap := slices.Index(m, "sudo dnf5 config-manager setopt rpmfusion-free.enabled=1"), slices.Index(m, "sudo dnf5 swap -y -q --setopt=clean_requirements_on_remove=0 --allowerasing ffmpeg-free ffmpeg")
	if enable < 0 || swap < enable {
		t.Fatalf("repo not repaired before the swap:\n  %s", strings.Join(m, "\n  "))
	}
	if p := b.mustPlan(); p.HasChanges() {
		t.Fatalf("second plan:\n%s", planLines(p))
	}
}

func TestReleaseRemovalBlockedWhilePackagesNeedIt(t *testing.T) {
	b := newFedoraBox(t)
	b.spec(b.target(b.fp["free"]))
	b.mustApply()
	body := strings.Replace(b.target(b.fp["free"]), `    rpmfusion-free:
      package: "rpmfusion-free-release"
      url: "`+b.srv.URL+`/free/fedora/rpmfusion-free-release-${facts.version}.noarch.rpm"
      key_fingerprint: "`+b.fp["free"]+`"
`, "", 1)
	body = strings.Replace(body, "        requires:\n          - \"repos.release:rpmfusion-free\"\n", "", 1)
	b.spec(body)
	p := b.mustPlan()
	if c := p.ByAddr[resource.Addr(Release, "rpmfusion-free")]; c.Action != resource.Delete || c.Blocked != "still needed by packages.system:ffmpeg (from rpmfusion-free)" {
		t.Fatalf("removal: %s blocked=%q", c.Action, c.Blocked)
	}
}

func TestReleaseDroppingEverythingRestoresStock(t *testing.T) {
	b := newFedoraBox(t)
	b.spec(b.target(b.fp["free"]))
	b.mustApply()
	b.spec("")
	p := b.mustPlan()
	for _, c := range p.Pending() {
		if c.Blocked != "" {
			t.Fatalf("plan:\n%s", planLines(p))
		}
	}
	b.mustApply()
	s := b.sys
	for _, n := range []string{"ffmpeg", "intel-media-driver", "rpmfusion-free-release", "rpmfusion-nonfree-release"} {
		if _, ok := s.Installed[n]; ok {
			t.Errorf("%s still installed", n)
		}
	}
	for _, n := range []string{"ffmpeg-free", "libva-intel-media-driver"} {
		if _, ok := s.Installed[n]; !ok {
			t.Errorf("%s not restored", n)
		}
	}
	if p := b.mustPlan(); p.HasChanges() {
		t.Fatalf("plan after removal:\n%s", planLines(p))
	}
}

func TestReleaseSkippedOnApt(t *testing.T) {
	h := newHarness(t, debian)
	h.spec.Repos.Release = map[string]spec.ReleaseRepo{"rpmfusion-free": {Package: "rpmfusion-free-release", URL: "https://example.com/x.rpm", KeyFingerprint: "E9A491A3DE247814E7E067EAE06F8ECDD651FF2E"}}
	if cs := h.plan(); len(cs) != 0 {
		t.Fatalf("plan on apt: %s", summary(cs))
	}
	if n := h.rt.Notices(); len(n) != 1 || n[0] != "repos.release skipped: this system uses apt" {
		t.Fatalf("notices: %v", n)
	}
}

func TestReleaseDryRunChangesNothing(t *testing.T) {
	b := newFedoraBox(t)
	b.fake.DryRun = true
	b.mopts.DryRun = true
	b.spec(b.target(b.fp["free"]))
	b.mustApply()
	if _, ok := b.sys.Installed["rpmfusion-free-release"]; ok || b.sys.Imported != 0 {
		t.Fatal("dry run installed the release package")
	}
	if got := b.mutations(); !slices.Contains(got, "sudo dnf5 install -y -q ./rpmfusion-free-release-45.noarch.rpm") {
		t.Fatalf("dry run commands: %v", got)
	}
}
