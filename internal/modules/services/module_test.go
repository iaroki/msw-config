package services_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"msw/internal/resource"
	"msw/internal/testsys"
)

func TestUserScope(t *testing.T) {
	h := newHarness(t)
	h.lin.UserUnits["syncthing.service"] = &testsys.Unit{Enabled: "disabled"}
	h.spec("services:\n  syncthing:\n    scope: \"user\"\n    enabled: true\n    running: true\n")
	p, _ := h.apply()
	if got := summary(p); got != "update services:syncthing" {
		t.Fatalf("plan: %s", got)
	}
	if c := p.ByAddr[resource.Addr("services", "syncthing")]; c.Label != "adopt+enable+start" {
		t.Fatalf("label: %s", c.Label)
	}
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"systemctl --user enable --now syncthing"}) {
		t.Fatalf("mutations: %v", muts)
	}
	if u := h.lin.UserUnits["syncthing.service"]; u.Enabled != "enabled" || !u.Active {
		t.Fatalf("unit: %+v", u)
	}
	a, _ := h.state().Get(resource.Addr("services", "syncthing"))
	if a.String("scope") != "user" || a.Map("previous").Bool("enabled") {
		t.Fatalf("state: %v", a)
	}
	h.spec("")
	h.apply()
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"systemctl --user disable --now syncthing"}) {
		t.Fatalf("restore: %v", muts)
	}
}

func TestUnitThatCannotBeEnabled(t *testing.T) {
	for _, state := range []string{"static", "indirect", "generated", "alias"} {
		h := newHarness(t)
		h.lin.Units["fstrim.service"] = &testsys.Unit{Enabled: state}
		for _, enabled := range []string{"true", "false"} {
			h.spec("services:\n  fstrim.service:\n    enabled: " + enabled + "\n    running: true\n")
			if err := h.planErr(); !strings.Contains(err.Error(), "unit fstrim.service is "+state+", so systemctl cannot enable or disable it; drop enabled:") {
				t.Fatalf("%s: error: %v", state, err)
			}
		}
		h.spec("services:\n  fstrim.service:\n    running: true\n")
		h.apply()
		if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo systemctl start fstrim.service"}) {
			t.Fatalf("%s: mutations: %v", state, muts)
		}
		if _, p := h.plan(); p.HasChanges() {
			t.Fatalf("%s: re-plan: %s", state, summary(p))
		}
	}
}

func TestRuntimeEnabledUnit(t *testing.T) {
	h := newHarness(t)
	h.lin.Units["ssh.service"] = &testsys.Unit{Enabled: "enabled-runtime", Active: true}
	h.spec("services:\n  ssh:\n    enabled: false\n")
	if p, _ := h.apply(); summary(p) != "adopt services:ssh" {
		t.Fatalf("disabled at boot: %s", summary(p))
	}
	h.spec("services:\n  ssh:\n    enabled: true\n")
	p, _ := h.apply()
	if c := p.ByAddr[resource.Addr("services", "ssh")]; c.Action != resource.Update || c.Label != "enable" {
		t.Fatalf("enable: %+v", c)
	}
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo systemctl enable ssh"}) {
		t.Fatalf("mutations: %v", muts)
	}
	if _, p := h.plan(); p.HasChanges() {
		t.Fatalf("re-plan: %s", summary(p))
	}
}

func TestMaskedUnit(t *testing.T) {
	h := newHarness(t)
	h.lin.Units["bluetooth.service"] = &testsys.Unit{Enabled: "masked"}
	h.spec("services:\n  bluetooth:\n    enabled: true\n")
	if err := h.planErr(); !strings.Contains(err.Error(), `unit bluetooth is masked; run "systemctl unmask bluetooth" first`) {
		t.Fatalf("error: %v", err)
	}
	h.spec("services:\n  bluetooth:\n    enabled: false\n    running: false\n")
	if p, _ := h.apply(); summary(p) != "adopt services:bluetooth" {
		t.Fatalf("plan: %s", summary(p))
	}
}

func TestAdoptDriftAndForget(t *testing.T) {
	h := newHarness(t)
	h.lin.Units["ssh.service"] = &testsys.Unit{Enabled: "enabled", Active: true}
	h.spec("services:\n  ssh:\n    enabled: true\n    running: true\n")
	p, _ := h.apply()
	if got := summary(p); got != "adopt services:ssh" || len(h.fake.Mutations()) != 0 {
		t.Fatalf("plan: %s, ran %v", got, h.fake.Mutations())
	}
	h.lin.Units["ssh.service"].Active = false
	p, _ = h.apply()
	c := p.ByAddr[resource.Addr("services", "ssh")]
	if c.Action != resource.Update || c.Label != "start" || !c.Drift {
		t.Fatalf("drift: %+v", c)
	}
	h.spec("")
	p, _ = h.apply()
	c = p.ByAddr[resource.Addr("services", "ssh")]
	if c.Action != resource.Forget || len(h.fake.Mutations()) != 0 {
		t.Fatalf("removal: %+v, ran %v", c, h.fake.Mutations())
	}
	if u := h.lin.Units["ssh.service"]; u.Enabled != "enabled" || !u.Active {
		t.Fatalf("adopted unit changed: %+v", u)
	}
}

func TestDisableAndRestore(t *testing.T) {
	h := newHarness(t)
	h.lin.Units["cups.service"] = &testsys.Unit{Enabled: "enabled", Active: true}
	h.lin.Units["avahi-daemon.service"] = &testsys.Unit{Enabled: "enabled", Active: true}
	h.spec("services:\n  cups:\n    enabled: false\n    running: false\n  avahi-daemon:\n    enabled: false\n    running: false\n")
	h.apply()
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo systemctl disable --now avahi-daemon cups"}) {
		t.Fatalf("mutations: %v", muts)
	}
	h.spec("services:\n  avahi-daemon:\n    enabled: false\n    running: false\n")
	p, _ := h.apply()
	if c := p.ByAddr[resource.Addr("services", "cups")]; c.Action != resource.Delete || c.Label != "enable+start" {
		t.Fatalf("restore: %+v", c)
	}
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo systemctl enable --now cups"}) {
		t.Fatalf("mutations: %v", muts)
	}
}

func TestRunningOnlyLeavesEnabledAlone(t *testing.T) {
	h := newHarness(t)
	h.lin.Units["docker.service"] = &testsys.Unit{Enabled: "enabled"}
	h.spec("services:\n  docker:\n    running: false\n")
	if p, _ := h.apply(); summary(p) != "adopt services:docker" {
		t.Fatalf("plan: %s", summary(p))
	}
	h.spec("services:\n  docker:\n    running: true\n")
	h.apply()
	if muts := h.fake.Mutations(); !slices.Equal(muts, []string{"sudo systemctl start docker"}) {
		t.Fatalf("mutations: %v", muts)
	}
}

func TestProviderInstalledWithoutUnit(t *testing.T) {
	h := newHarness(t)
	h.apt.Installed["foo"] = &testsys.AptPkg{Version: "1"}
	h.spec("packages:\n  system:\n    install:\n      - \"foo\"\nservices:\n  foo:\n    enabled: true\n")
	if err := h.planErr(); !strings.Contains(err.Error(), `unit "foo" does not exist, and packages.system:foo does not provide it`) {
		t.Fatalf("error: %v", err)
	}
}

func TestBatchFailureOnlyFailsTheBrokenUnit(t *testing.T) {
	h := newHarness(t)
	h.lin.Units["good.service"] = &testsys.Unit{Enabled: "disabled"}
	h.lin.Units["bad.service"] = &testsys.Unit{Enabled: "disabled", FailStart: true}
	h.spec("services:\n  good:\n    enabled: true\n    running: true\n  bad:\n    enabled: true\n    running: true\n")
	e, p := h.plan()
	h.fake.Reset()
	rep, err := e.Apply(context.Background(), p, h.store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 1 || !strings.Contains(rep.Err().Error(), "services:bad: sudo systemctl enable --now bad: exit status 1: Job for bad.service failed") {
		t.Fatalf("report: %v", rep.Err())
	}
	want := []string{"sudo systemctl enable --now bad good", "sudo systemctl enable --now bad", "sudo systemctl enable --now good"}
	if muts := h.fake.Mutations(); !slices.Equal(muts, want) {
		t.Fatalf("mutations: %v", muts)
	}
	a, ok := h.state().Get(resource.Addr("services", "good"))
	if !ok || !a.Bool("enabled") || !a.Bool("running") || a.Map("previous").Bool("enabled") || a.Map("previous").Bool("running") {
		t.Fatalf("good state: %v %v", a, ok)
	}
	a, ok = h.state().Get(resource.Addr("services", "bad"))
	if _, known := a["enabled"]; !ok || known || a.Map("previous").Bool("enabled") {
		t.Fatalf("bad state: %v %v", a, ok)
	}
}
