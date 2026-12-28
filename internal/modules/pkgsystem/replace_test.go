package pkgsystem_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"msw/internal/modules/pkgsystem"
	"msw/internal/resource"
)

const ffmpegSpec = `packages:
  system:
    install:
      - name: "ffmpeg"
        replaces:
          - "ffmpeg-free"
          - "lib*-free"
`

func ffmpegBox(t *testing.T) (*harness, *dnf) {
	t.Helper()
	h := newHarness(t, fedora)
	d := newDnf(h, map[string]string{"ffmpeg-free": "7.1-1.fc45", "libavcodec-free": "7.1-1.fc45", "obs-studio": "31.0-1.fc45"})
	d.conflicts["ffmpeg"] = []string{"ffmpeg-free", "libavcodec-free"}
	h.spec(ffmpegSpec)
	return h, d
}

func TestReplaceSwapsOnce(t *testing.T) {
	h, d := ffmpegBox(t)
	_, p := h.plan()
	c := p.ByAddr[pkg("ffmpeg")]
	if summary(p) != "update packages.system:ffmpeg" || c.Label != "swap" || c.Detail != "replaces ffmpeg-free" || c.Blocked != "" {
		t.Fatalf("plan: %s label=%q detail=%q blocked=%q", summary(p), c.Label, c.Detail, c.Blocked)
	}
	if !slices.Equal(c.Notes, []string{"erases: ffmpeg-free, libavcodec-free"}) || len(c.Collateral) != 0 {
		t.Fatalf("notes %v collateral %v", c.Notes, c.Collateral)
	}
	h.mustApply()
	want := []string{"sudo dnf5 swap -y -q --setopt=clean_requirements_on_remove=0 --allowerasing ffmpeg-free ffmpeg"}
	if got := h.fake.Mutations(); !slices.Equal(got, want) {
		t.Fatalf("mutations:\n got %v\nwant %v", got, want)
	}
	if _, ok := d.installed["libavcodec-free"]; ok {
		t.Fatal("libavcodec-free still installed")
	}
	if st, _ := h.state(pkg("ffmpeg")); st.String("replaced") != "ffmpeg-free" || st.String("origin") != "created" {
		t.Fatalf("state: %v", st)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}

	// ffmpeg-free comes back: one swap again, globs alone never remove anything.
	delete(d.installed, "ffmpeg")
	d.installed["ffmpeg-free"] = "7.1-1.fc45"
	_, p = h.plan()
	if c := p.ByAddr[pkg("ffmpeg")]; summary(p) != "update packages.system:ffmpeg" || c.Label != "swap" {
		t.Fatalf("drift plan: %s %q", summary(p), c.Label)
	}
}

func TestReplaceGlobsNeverTriggerRemoval(t *testing.T) {
	h, d := ffmpegBox(t)
	delete(d.installed, "ffmpeg-free")
	d.installed["ffmpeg"] = "7.1-1.fc45"
	_, p := h.plan()
	if c := p.ByAddr[pkg("ffmpeg")]; summary(p) != "adopt packages.system:ffmpeg" || c.Detail != "already installed" {
		t.Fatalf("plan: %s %q", summary(p), c.Detail)
	}
}

func TestReplaceNeitherInstalledAllowsErasing(t *testing.T) {
	h, d := ffmpegBox(t)
	delete(d.installed, "ffmpeg-free")
	h.mustApply()
	want := []string{"sudo dnf5 install -y -q --allowerasing ffmpeg"}
	if got := h.fake.Mutations(); !slices.Equal(got, want) {
		t.Fatalf("mutations:\n got %v\nwant %v", got, want)
	}
	if _, ok := d.installed["libavcodec-free"]; ok {
		t.Fatal("libavcodec-free still installed")
	}
}

func TestReplaceBothInstalledRemovesOld(t *testing.T) {
	h, d := ffmpegBox(t)
	d.installed["ffmpeg"] = "7.1-1.fc45"
	_, p := h.plan()
	c := p.ByAddr[pkg("ffmpeg")]
	if c.Action != resource.Update || c.Label != "replace" || c.Blocked != "" || !slices.Equal(c.Notes, []string{"erases: ffmpeg-free"}) {
		t.Fatalf("plan: %s %q blocked=%q notes=%v", c.Action, c.Label, c.Blocked, c.Notes)
	}
	h.mustApply()
	if got := h.fake.Mutations(); !slices.Equal(got, []string{"sudo dnf5 remove -y -q --setopt=clean_requirements_on_remove=0 ffmpeg-free", "sudo dnf5 mark user -y ffmpeg"}) {
		t.Fatalf("mutations: %v", got)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
}

// RPM Fusion's intel-media-driver provides libva-intel-media-driver: provider matching must not mistake them.
func TestReplaceMatchesExactNames(t *testing.T) {
	h := newHarness(t, fedora)
	d := newDnf(h, map[string]string{"libva-intel-media-driver": "25.1-1.fc45"})
	d.provides["intel-media-driver"] = "libva-intel-media-driver"
	d.conflicts["intel-media-driver"] = []string{"libva-intel-media-driver"}
	h.spec("packages:\n  system:\n    install:\n      - name: \"intel-media-driver\"\n        replaces:\n          - \"libva-intel-media-driver\"\n")
	if _, p := h.plan(); p.ByAddr[pkg("intel-media-driver")].Label != "swap" {
		t.Fatalf("provider taken for the target: %s %q", summary(p), p.ByAddr[pkg("intel-media-driver")].Detail)
	}
	h.mustApply()
	d.provides["libva-intel-media-driver"] = "intel-media-driver"
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("the target's provides triggered a change: %s", summary(p))
	}
}

func TestProvidedAdoptNamesTheProvider(t *testing.T) {
	h := newHarness(t, fedora)
	d := newDnf(h, map[string]string{"libva-intel-media-driver": "25.1-1.fc45"})
	d.provides["intel-media-driver"] = "libva-intel-media-driver"
	h.spec("packages:\n  system:\n    install:\n      - \"intel-media-driver\"\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("intel-media-driver")]; c.Detail != "already installed as libva-intel-media-driver, which provides intel-media-driver" {
		t.Fatalf("detail: %q", c.Detail)
	}
}

func TestReplaceCollateral(t *testing.T) {
	h, d := ffmpegBox(t)
	d.conflicts["ffmpeg"] = append(d.conflicts["ffmpeg"], "obs-studio")
	_, p := h.plan()
	if c := p.ByAddr[pkg("ffmpeg")]; c.Blocked != "replacing also takes other packages; use --allow-collateral" || !slices.Equal(c.Collateral, []string{"obs-studio"}) {
		t.Fatalf("auto mode: blocked=%q collateral=%v", c.Blocked, c.Collateral)
	}
	h.mopts.Interactive = true
	if _, p := h.plan(); p.ByAddr[pkg("ffmpeg")].Blocked != "" || !slices.Equal(p.ByAddr[pkg("ffmpeg")].Collateral, []string{"obs-studio"}) {
		t.Fatalf("interactive mode: %+v", p.ByAddr[pkg("ffmpeg")])
	}
	h.mopts.Interactive, h.mopts.AllowCollateral = false, true
	if _, p := h.plan(); p.ByAddr[pkg("ffmpeg")].Blocked != "" {
		t.Fatalf("--allow-collateral: %q", p.ByAddr[pkg("ffmpeg")].Blocked)
	}
	h.spec(ffmpegSpec + "      - \"obs-studio\"\n")
	if _, p := h.plan(); p.ByAddr[pkg("ffmpeg")].Blocked != "collateral removal: obs-studio is installed by the spec" {
		t.Fatalf("spec package: %q", p.ByAddr[pkg("ffmpeg")].Blocked)
	}
	d.conflicts["ffmpeg"] = []string{"ffmpeg-free", "sudo"}
	d.installed["sudo"] = "1.9-1.fc45"
	if _, p := h.plan(); !strings.HasPrefix(p.ByAddr[pkg("ffmpeg")].Blocked, "collateral removal: sudo is the privilege tool") {
		t.Fatalf("guarded package: %q", p.ByAddr[pkg("ffmpeg")].Blocked)
	}
}

func TestFailedSwapKeepsState(t *testing.T) {
	h, d := ffmpegBox(t)
	d.failSwap = "Error: Transaction failed: Rpm transaction failed."
	if _, err := h.apply(); err == nil || !strings.Contains(err.Error(), "Rpm transaction failed") {
		t.Fatalf("apply: %v", err)
	}
	if st, ok := h.state(pkg("ffmpeg")); ok {
		t.Fatalf("failed swap wrote state: %v", st)
	}
	if _, ok := d.installed["ffmpeg-free"]; !ok {
		t.Fatal("ffmpeg-free removed by the failed swap")
	}
	d.failSwap = ""
	h.mustApply()
	if st, _ := h.state(pkg("ffmpeg")); st.String("replaced") != "ffmpeg-free" {
		t.Fatalf("state after rerun: %v", st)
	}
}

func TestDroppedReplacementSwapsBack(t *testing.T) {
	h, d := ffmpegBox(t)
	h.mustApply()
	h.spec(ffmpegSpec + "      - \"htop\"\n")
	h.mustApply()
	if st, _ := h.state(pkg("ffmpeg")); st.String("replaced") != "ffmpeg-free" {
		t.Fatalf("an unrelated apply dropped the replaced packages: %v", st)
	}
	d.conflicts["ffmpeg-free"] = []string{"ffmpeg"}
	h.spec("packages:\n  system:\n    install:\n      - \"htop\"\n")
	_, p := h.plan()
	c := p.ByAddr[pkg("ffmpeg")]
	if c.Action != resource.Delete || c.Label != "swap back" || c.Detail != "restores ffmpeg-free (removed from spec)" || c.Blocked != "" {
		t.Fatalf("plan: %s %q %q blocked=%q", c.Action, c.Label, c.Detail, c.Blocked)
	}
	h.mustApply()
	if got := h.fake.Mutations(); !slices.Equal(got, []string{"sudo dnf5 swap -y -q --setopt=clean_requirements_on_remove=0 --allowerasing ffmpeg ffmpeg-free"}) {
		t.Fatalf("mutations: %v", got)
	}
	if _, ok := d.installed["ffmpeg-free"]; !ok {
		t.Fatal("ffmpeg-free not restored")
	}
	if _, ok := h.state(pkg("ffmpeg")); ok {
		t.Fatal("state kept after swap back")
	}
}

func TestUnavailablePackageBlockedAtPlan(t *testing.T) {
	h := newHarness(t, fedora)
	d := newDnf(h, map[string]string{})
	d.available = map[string]bool{"gstreamer1-plugin-libav": true, "htop": true}
	h.spec("packages:\n  system:\n    install:\n      - \"gstreamer1-plugins-libav\"\n      - \"gstreamer1-plugin-libav\"\n      - \"htop\"\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("gstreamer1-plugins-libav")]; c.Blocked != "no package gstreamer1-plugins-libav in the enabled repos" {
		t.Fatalf("missing package: %q", c.Blocked)
	}
	for _, n := range []string{"gstreamer1-plugin-libav", "htop"} {
		if c := p.ByAddr[pkg(n)]; c.Blocked != "" {
			t.Fatalf("%s: %q", n, c.Blocked)
		}
	}
	if m := h.fake.Mutations(); len(m) != 0 {
		t.Fatalf("plan changed the system: %v", m)
	}
}

func TestConflictingInstallBlockedAtPlan(t *testing.T) {
	h, _ := ffmpegBox(t)
	h.spec("packages:\n  system:\n    install:\n      - \"ffmpeg\"\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("ffmpeg")]; !strings.HasPrefix(c.Blocked, "dnf cannot install it: Problem: problem with installed package") {
		t.Fatalf("blocked: %q", c.Blocked)
	}
}

func TestTransactionOptionsSplitBatches(t *testing.T) {
	h := newHarness(t, fedora)
	newDnf(h, map[string]string{})
	h.spec(`packages:
  system:
    install:
      - "htop"
      - name: "@multimedia"
        weak_deps: false
        exclude_packages:
          - "PackageKit-gstreamer-plugin"
          - "libva-intel-media-driver"
      - "jq"
`)
	h.plan()
	sims := 0
	for _, c := range h.fake.Calls {
		if slices.Contains(c.Argv, "--assumeno") && slices.Contains(c.Argv, "--exclude=libva-intel-media-driver") {
			sims++
		}
	}
	if sims != 1 {
		t.Fatalf("group options not simulated with their own transaction: %v", h.fake.Commands())
	}
	h.mustApply()
	want := []string{
		"sudo dnf5 install -y -q --setopt=install_weak_deps=False --exclude=PackageKit-gstreamer-plugin --exclude=libva-intel-media-driver @multimedia",
		"sudo dnf5 install -y -q htop jq",
	}
	if got := h.fake.Mutations(); !slices.Equal(got, want) {
		t.Fatalf("mutations:\n got %v\nwant %v", got, want)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("idempotence: %s", summary(p))
	}
}

func TestReleasePackageHandedOver(t *testing.T) {
	h := newHarness(t, fedora)
	newDnf(h, map[string]string{"rpmfusion-free-release": "45-1"})
	st, err := h.store.Load("spec.yaml")
	if err != nil {
		t.Fatal(err)
	}
	st.Set(pkg("rpmfusion-free-release"), resource.Attrs{"origin": "adopted", "version": "45-1"})
	if err := h.store.Save(st, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.spec("repos:\n  release:\n    rpmfusion-free:\n      package: \"rpmfusion-free-release\"\n      url: \"https://example.com/r.rpm\"\n      key_fingerprint: \"E9A491A3DE247814E7E067EAE06F8ECDD651FF2E\"\npackages:\n  system:\n    install: []\n")
	_, p := h.plan()
	if c := p.ByAddr[pkg("rpmfusion-free-release")]; c.Action != resource.Forget || !c.StateOnly {
		t.Fatalf("handover: %s %q", c.Action, c.Detail)
	}
	h.mustApply()
	if m := h.fake.Mutations(); len(m) != 0 {
		t.Fatalf("handover changed the system: %v", m)
	}
}

func TestSimulationNeedsNoMutation(t *testing.T) {
	h, _ := ffmpegBox(t)
	h.plan()
	for _, c := range h.fake.Calls {
		if slices.Contains(c.Argv, "--assumeno") && (c.Mutates || !c.Sudo) {
			t.Fatalf("simulation %s: mutates=%v sudo=%v", c, c.Mutates, c.Sudo)
		}
	}
}

// Output of dnf5 5.4 on Fedora 45 for `swap ffmpeg-free ffmpeg` without RPM Fusion: ffmpeg-free provides ffmpeg.
const dnf5ProviderSwap = `Updating and loading repositories:
Repositories loaded.
Package "ffmpeg-free-9.0.3-1.fc45.aarch64" is already installed.
Problem: cannot install the best candidate for the job
  - conflicting requests

Package                  Arch    Version        Repository      Size
Reinstalling:
 ffmpeg-free             aarch64 0:9.0.3-1.fc45 updates      2.6 MiB
   replacing ffmpeg-free aarch64 0:9.0.3-1.fc45 updates      2.6 MiB

Transaction Summary:
 Reinstalling:       1 package
 Replacing:          1 package

Operation aborted by the user.
`

const dnf5UpgradeAndObsolete = `Package                        Arch   Version         Repository        Size
Installing:
 ffmpeg                        x86_64 7.1.1-3.fc45    rpmfusion-free   1.0 MiB
   replacing ffmpeg-free       x86_64 7.1.1-1.fc45    updates          2.6 MiB
Upgrading:
 libva                         x86_64 2.22.0-2.fc45   updates        300.0 KiB
   replacing libva             x86_64 2.22.0-1.fc45   updates        300.0 KiB
Removing:
 libavcodec-free               x86_64 7.1.1-1.fc45    updates         10.0 MiB

Transaction Summary:
Operation aborted by the user.
`

func TestParseDnfInstalledAndErased(t *testing.T) {
	cases := []struct {
		name, out         string
		installed, erased string
	}{
		{"provider reinstall", dnf5ProviderSwap, "ffmpeg-free", ""},
		{"upgrade is not erased", dnf5UpgradeAndObsolete, "ffmpeg,libva", "libavcodec-free,ffmpeg-free"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := strings.Join(pkgsystem.ParseDnfInstalled([]byte(c.out)), ","); got != c.installed {
				t.Errorf("installed %q, want %q", got, c.installed)
			}
			var erased []string
			for _, p := range pkgsystem.ParseDnfErased([]byte(c.out)) {
				erased = append(erased, p.Name)
			}
			if got := strings.Join(erased, ","); got != c.erased {
				t.Errorf("erased %q, want %q", got, c.erased)
			}
		})
	}
}
