package graph

import (
	"fmt"
	"strings"
	"testing"

	"msw/internal/resource"
)

func a(s string) resource.Address {
	x, err := resource.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return x
}

var ranks = map[string]int{"system": 0, "repos.apt": 1, "packages.system": 2, "users": 5, "files": 6, "services": 7}

func rank(x resource.Address) int { return ranks[x.Module] }

func flat(ws [][]resource.Address) string {
	var parts []string
	for _, w := range ws {
		var s []string
		for _, x := range w {
			s = append(s, x.String())
		}
		parts = append(parts, strings.Join(s, ","))
	}
	return strings.Join(parts, " | ")
}

func keydGraph() *Graph {
	g := New()
	g.AddEdge(Edge{From: a("services:keyd"), To: a("packages.system:keyd"), Kind: Hard})
	g.AddEdge(Edge{From: a("services:keyd"), To: a("files:/etc/keyd/default.conf"), Kind: Hard})
	g.AddEdge(Edge{From: a("files:/etc/keyd/default.conf"), To: a("packages.system:keyd"), Kind: Hard})
	g.AddEdge(Edge{From: a("users:u/group/keyd"), To: a("packages.system:keyd"), Kind: Hard})
	g.AddEdge(Edge{From: a("packages.system:keyd"), To: a("repos.apt:x"), Kind: Order})
	return g
}

func TestWavesCreate(t *testing.T) {
	g := keydGraph()
	ch := map[resource.Address]bool{}
	for _, n := range g.Nodes() {
		ch[n] = true
	}
	ws, err := g.Waves(ch, nil, rank)
	if err != nil {
		t.Fatal(err)
	}
	want := "repos.apt:x | packages.system:keyd | users:u/group/keyd,files:/etc/keyd/default.conf | services:keyd"
	if got := flat(ws); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWavesThroughUnchanged(t *testing.T) {
	g := keydGraph()
	ch := map[resource.Address]bool{a("repos.apt:x"): true, a("services:keyd"): true}
	ws, _ := g.Waves(ch, nil, rank)
	if got := flat(ws); got != "repos.apt:x | services:keyd" {
		t.Fatalf("got %s", got)
	}
}

func TestWavesRemovalReversed(t *testing.T) {
	g := New()
	g.AddEdge(Edge{From: a("packages.system:terraform"), To: a("repos.apt:hashicorp"), Kind: Hard})
	ch := map[resource.Address]bool{a("packages.system:terraform"): true, a("repos.apt:hashicorp"): true}
	ws, err := g.Waves(ch, ch, rank)
	if err != nil {
		t.Fatal(err)
	}
	if got := flat(ws); got != "packages.system:terraform | repos.apt:hashicorp" {
		t.Fatalf("got %s", got)
	}
}

func TestCycleAndClosure(t *testing.T) {
	g := New()
	g.AddEdge(Edge{From: a("x:a"), To: a("x:b")})
	g.AddEdge(Edge{From: a("x:b"), To: a("x:c")})
	g.AddEdge(Edge{From: a("x:c"), To: a("x:a")})
	err := g.FindCycle()
	if err == nil || err.Error() != "dependency cycle: x:a -> x:b -> x:c -> x:a" {
		t.Fatalf("cycle: %v", err)
	}
	k := keydGraph()
	added := k.Closure(map[resource.Address]bool{a("services:keyd"): true}, nil)
	if len(added) != 3 || !added[a("repos.apt:x")] {
		t.Fatalf("closure: %v", added)
	}
	added = k.Closure(map[resource.Address]bool{a("services:keyd"): true}, func(x resource.Address) bool { return x.Module == "files" })
	if added[a("files:/etc/keyd/default.conf")] {
		t.Fatal("skip ignored")
	}
	added = k.Closure(map[resource.Address]bool{a("services:keyd"): true, a("packages.system:keyd"): true}, nil)
	if fmt.Sprint(sortedKeys(added)) != "[files:/etc/keyd/default.conf repos.apt:x]" {
		t.Fatalf("closure returned a selected node: %v", added)
	}
}

func sortedKeys(m map[resource.Address]bool) []resource.Address {
	var out []resource.Address
	for x := range m {
		out = append(out, x)
	}
	resource.SortAddresses(out)
	return out
}

func TestWavesMixed(t *testing.T) {
	g := New()
	// A new package from a repo, while an old service and its package go away.
	g.AddEdge(Edge{From: a("packages.system:terraform"), To: a("repos.apt:hashicorp"), Kind: Hard})
	g.AddEdge(Edge{From: a("services:old"), To: a("packages.system:old"), Kind: Hard})
	g.AddEdge(Edge{From: a("packages.system:old"), To: a("repos.apt:hashicorp"), Kind: Order})
	ch := map[resource.Address]bool{}
	for _, n := range g.Nodes() {
		ch[n] = true
	}
	rm := map[resource.Address]bool{a("services:old"): true, a("packages.system:old"): true}
	ws, err := g.Waves(ch, rm, rank)
	if err != nil {
		t.Fatal(err)
	}
	want := "repos.apt:hashicorp,services:old | packages.system:terraform,packages.system:old"
	if got := flat(ws); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWavesRemovalDoesNotWaitOnDependency(t *testing.T) {
	g := New()
	g.AddEdge(Edge{From: a("services:keyd"), To: a("packages.system:keyd"), Kind: Hard})
	ch := map[resource.Address]bool{a("services:keyd"): true, a("packages.system:keyd"): true}
	ws, err := g.Waves(ch, map[resource.Address]bool{a("services:keyd"): true}, rank)
	if err != nil {
		t.Fatal(err)
	}
	if got := flat(ws); got != "packages.system:keyd,services:keyd" {
		t.Fatalf("got %s", got)
	}
}

func TestWavesIncludeNodesOutsideGraph(t *testing.T) {
	ws, err := New().Waves(map[resource.Address]bool{a("packages.system:evolution"): true}, map[resource.Address]bool{a("packages.system:evolution"): true}, rank)
	if err != nil || flat(ws) != "packages.system:evolution" {
		t.Fatalf("got %v %v", ws, err)
	}
	if ws, err := New().Waves(nil, nil, rank); err != nil || len(ws) != 0 {
		t.Fatalf("empty: %v %v", ws, err)
	}
}

func TestAddEdgeUpgradesOrderToHard(t *testing.T) {
	g := New()
	g.AddEdge(Edge{From: a("x:a"), To: a("x:b"), Kind: Order, Reason: "rule"})
	g.AddEdge(Edge{From: a("x:a"), To: a("x:b"), Kind: Hard, Reason: "requires"})
	g.AddEdge(Edge{From: a("x:a"), To: a("x:b"), Kind: Order, Reason: "rule again"})
	g.AddEdge(Edge{From: a("x:a"), To: a("x:a"), Kind: Hard})
	deps, rev := g.Deps(a("x:a")), g.Dependents(a("x:b"))
	if len(deps) != 1 || deps[0].Kind != Hard || deps[0].Reason != "requires" || len(rev) != 1 || rev[0].Kind != Hard {
		t.Fatalf("deps %v, dependents %v", deps, rev)
	}
	if err := g.FindCycle(); err != nil {
		t.Fatalf("self edge made a cycle: %v", err)
	}
}
