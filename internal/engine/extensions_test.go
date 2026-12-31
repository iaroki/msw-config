package engine_test

import (
	"context"
	"strings"
	"testing"

	"msw/internal/modules"
	"msw/internal/resource"
)

type lastMod struct{ fakeMod }

func (lastMod) RunsLast() {}

func (lastMod) Explicit(d *resource.Desired) bool { return len(d.Requires) > 0 }

func TestRunsLastOrdersAfterEverything(t *testing.T) {
	f := newFixture(t)
	f.pkg.desired = []*resource.Desired{want("pkg:a", "1")}
	f.svc.desired = []*resource.Desired{want("svc:x", "1", "scr:needed")}
	f.repo.desired = []*resource.Desired{want("repo:r", "1")}
	scr := &lastMod{fakeMod{w: f.w, name: "scr", rank: modules.RankScripts}}
	scr.desired = []*resource.Desired{want("scr:free", "1"), want("scr:needed", "1"), want("scr:pinned", "1", "repo:r")}
	e := f.engine()
	e.Modules = append(e.Modules, scr)
	p, err := e.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wave := map[string]int{}
	for i, w := range p.Waves {
		for _, a := range w {
			wave[a.String()] = i
		}
	}
	if wave["scr:free"] <= wave["pkg:a"] || wave["scr:free"] <= wave["repo:r"] {
		t.Fatalf("free script must run last: %v", p.Waves)
	}
	if wave["svc:x"] <= wave["scr:needed"] {
		t.Fatalf("a resource that requires a script still follows it: %v", p.Waves)
	}
	if wave["scr:needed"] <= wave["pkg:a"] {
		t.Fatalf("needed script still runs after unrelated resources: %v", p.Waves)
	}
	if wave["scr:pinned"] != wave["repo:r"]+1 {
		t.Fatalf("explicit requires replace runs-last ordering: %v", p.Waves)
	}
}

func TestUnknownDesiredIsSkippedOrFails(t *testing.T) {
	f := newFixture(t)
	d := want("pkg:secret", "1")
	d.Unknown = true
	f.pkg.desired = []*resource.Desired{d, want("pkg:plain", "1")}
	if _, err := f.engine().Plan(context.Background()); err == nil || !strings.Contains(err.Error(), "pkg:secret: unknown") {
		t.Fatalf("unknown must fail the plan: %v", err)
	}
	f.mopts.SkipSensitive = true
	_, p := f.plan()
	c := p.ByAddr[addr("pkg:secret")]
	if c == nil || c.Action != resource.Noop || !strings.Contains(c.Detail, "unknown") {
		t.Fatalf("skipped: %+v", c)
	}
	if p.ByAddr[addr("pkg:plain")].Action != resource.Create {
		t.Fatal("others still plan")
	}
}
