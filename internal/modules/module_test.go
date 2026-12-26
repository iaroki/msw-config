package modules

import (
	"slices"
	"testing"

	"msw/internal/resource"
)

func TestThreeWay(t *testing.T) {
	a := resource.Addr("pkg", "x")
	d := &resource.Desired{Addr: a}
	present, absent := &resource.Live{Exists: true}, &resource.Live{}
	for _, c := range []struct {
		name    string
		it      PlanItem
		equal   bool
		action  resource.Action
		label   string
		drift   bool
		stateOK bool
	}{
		{"spec only, absent", PlanItem{Desired: d, Live: absent}, false, resource.Create, "create", false, false},
		{"spec only, matches", PlanItem{Desired: d, Live: present}, true, resource.Adopt, "adopt", false, true},
		{"spec only, differs", PlanItem{Desired: d, Live: present}, false, resource.Update, "adopt+update", false, false},
		{"spec and state, absent", PlanItem{Desired: d, InState: true, Live: absent}, false, resource.Recreate, "recreate", true, false},
		{"spec and state, differs", PlanItem{Desired: d, InState: true, Live: present}, false, resource.Update, "update", false, false},
		{"spec and state, matches", PlanItem{Desired: d, InState: true, Live: present}, true, resource.Noop, "", false, false},
		{"state only, present", PlanItem{InState: true, Live: present}, false, resource.Delete, "delete", false, false},
		{"state only, absent", PlanItem{InState: true, Live: absent}, false, resource.Forget, "forget", false, true},
		{"remove list, present", PlanItem{Absent: true, Live: present}, false, resource.Remove, "remove", false, false},
		{"remove list, absent", PlanItem{Absent: true, Live: absent}, false, resource.Noop, "", false, false},
		{"remove list, nil live", PlanItem{Absent: true}, false, resource.Noop, "", false, false},
		{"nothing", PlanItem{Live: present}, false, resource.Noop, "", false, false},
	} {
		c.it.Addr = a
		ch := ThreeWay(&c.it, c.equal, nil)
		if ch.Action != c.action || ch.Label != c.label || ch.Drift != c.drift || ch.StateOnly != c.stateOK || ch.Addr != a {
			t.Errorf("%s: %s %q drift=%v stateOnly=%v", c.name, ch.Action, ch.Label, ch.Drift, ch.StateOnly)
		}
	}
}

func TestRuntimeQueues(t *testing.T) {
	rt := &Runtime{}
	rt.Notice("log out %s", "now")
	rt.Notice("log out %s", "now")
	if n := rt.Notices(); !slices.Equal(n, []string{"log out now"}) {
		t.Fatalf("notices: %v", n)
	}
	rt.AddHandler(Handler{Cmd: "systemctl reload x", Sudo: true, Source: resource.Addr("files", "/a")})
	rt.AddHandler(Handler{Cmd: "systemctl reload x", Sudo: true, Source: resource.Addr("files", "/b")})
	rt.AddHandler(Handler{Cmd: "systemctl reload x", Source: resource.Addr("files", "/c")})
	if h := rt.TakeHandlers(); len(h) != 2 || len(rt.TakeHandlers()) != 0 {
		t.Fatalf("handlers: %v", h)
	}
	c := &resource.Change{Addr: resource.Addr("pkg", "x"), Action: resource.Create}
	rt.SetPending(c)
	if rt.Pending(c.Addr) != c || rt.Pending(resource.Addr("pkg", "y")) != nil {
		t.Fatal("pending")
	}
	if rt.Shared("k") != nil {
		t.Fatal("shared default")
	}
	rt.SetShared("k", 1)
	if rt.Shared("k") != 1 {
		t.Fatal("shared")
	}
}

func TestInventory(t *testing.T) {
	inv := &Inventory{
		Desired: map[resource.Address]*resource.Desired{resource.Addr("pkg", "b"): {}, resource.Addr("svc", "s"): {}},
		State:   map[resource.Address]resource.Attrs{resource.Addr("pkg", "a"): nil, resource.Addr("pkg", "b"): nil},
	}
	if got := inv.InModule("pkg"); !slices.Equal(got, []resource.Address{resource.Addr("pkg", "a"), resource.Addr("pkg", "b")}) {
		t.Fatalf("in module: %v", got)
	}
	if !inv.Has(resource.Addr("pkg", "a")) || !inv.Has(resource.Addr("svc", "s")) || inv.Has(resource.Addr("svc", "t")) {
		t.Fatal("has")
	}
}
