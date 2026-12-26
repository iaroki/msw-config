// Package graph holds resource dependencies: building, cycle detection,
// selection closure and execution waves.
package graph

import (
	"fmt"
	"sort"
	"strings"

	"msw/internal/resource"
)

type EdgeKind int

const (
	// Hard edges are real dependencies: validated, and they block removals that would break a dependent.
	Hard EdgeKind = iota
	// Order edges only sequence work (repos before packages).
	Order
)

// Edge means From requires To.
type Edge struct {
	From, To resource.Address
	Kind     EdgeKind
	// Reason says where the edge came from: "requires", "inferred: same name", "rule: ...".
	Reason string
}

func (e Edge) String() string { return e.From.String() + " -> " + e.To.String() }

type Graph struct {
	edges map[resource.Address][]Edge
	rev   map[resource.Address][]Edge
	nodes map[resource.Address]bool
}

func New() *Graph {
	return &Graph{edges: map[resource.Address][]Edge{}, rev: map[resource.Address][]Edge{}, nodes: map[resource.Address]bool{}}
}

func (g *Graph) AddNode(a resource.Address) { g.nodes[a] = true }

func (g *Graph) AddEdge(e Edge) {
	if e.From == e.To {
		return
	}
	for i, x := range g.edges[e.From] {
		if x.To == e.To {
			if e.Kind == Hard && x.Kind == Order {
				g.edges[e.From][i] = e
				for j, r := range g.rev[e.To] {
					if r.From == e.From {
						g.rev[e.To][j] = e
					}
				}
			}
			return
		}
	}
	g.nodes[e.From], g.nodes[e.To] = true, true
	g.edges[e.From] = append(g.edges[e.From], e)
	g.rev[e.To] = append(g.rev[e.To], e)
}

// Deps returns the edges leaving a, sorted by target.
func (g *Graph) Deps(a resource.Address) []Edge {
	out := append([]Edge(nil), g.edges[a]...)
	sort.Slice(out, func(i, j int) bool { return out[i].To.String() < out[j].To.String() })
	return out
}

// Dependents returns the edges arriving at a, sorted by source.
func (g *Graph) Dependents(a resource.Address) []Edge {
	out := append([]Edge(nil), g.rev[a]...)
	sort.Slice(out, func(i, j int) bool { return out[i].From.String() < out[j].From.String() })
	return out
}

func (g *Graph) Nodes() []resource.Address {
	out := make([]resource.Address, 0, len(g.nodes))
	for a := range g.nodes {
		out = append(out, a)
	}
	resource.SortAddresses(out)
	return out
}

func (g *Graph) Edges() []Edge {
	var out []Edge
	for _, es := range g.edges {
		out = append(out, es...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].From != out[j].From {
			return out[i].From.String() < out[j].From.String()
		}
		return out[i].To.String() < out[j].To.String()
	})
	return out
}

// CycleError reports a dependency cycle with its path.
type CycleError struct{ Path []resource.Address }

func (e *CycleError) Error() string {
	parts := make([]string, len(e.Path))
	for i, a := range e.Path {
		parts[i] = a.String()
	}
	return "dependency cycle: " + strings.Join(parts, " -> ")
}

// FindCycle returns the first cycle found in deterministic order, or nil.
func (g *Graph) FindCycle() error {
	const (
		white = iota
		grey
		black
	)
	color := map[resource.Address]int{}
	var stack []resource.Address
	var visit func(a resource.Address) error
	visit = func(a resource.Address) error {
		color[a] = grey
		stack = append(stack, a)
		for _, e := range g.Deps(a) {
			switch color[e.To] {
			case grey:
				i := len(stack) - 1
				for stack[i] != e.To {
					i--
				}
				path := append(append([]resource.Address(nil), stack[i:]...), e.To)
				return &CycleError{Path: path}
			case white:
				if err := visit(e.To); err != nil {
					return err
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[a] = black
		return nil
	}
	for _, a := range g.Nodes() {
		if color[a] == white {
			if err := visit(a); err != nil {
				return err
			}
		}
	}
	return nil
}

// Closure returns every transitive dependency of the selected nodes that is not selected itself.
// Nodes for which skip returns true are neither added nor followed.
func (g *Graph) Closure(selected map[resource.Address]bool, skip func(resource.Address) bool) map[resource.Address]bool {
	added := map[resource.Address]bool{}
	queue := make([]resource.Address, 0, len(selected))
	for a := range selected {
		queue = append(queue, a)
	}
	seen := map[resource.Address]bool{}
	for len(queue) > 0 {
		a := queue[0]
		queue = queue[1:]
		if seen[a] {
			continue
		}
		seen[a] = true
		for _, e := range g.edges[a] {
			if skip != nil && skip(e.To) {
				continue
			}
			if !selected[e.To] {
				added[e.To] = true
			}
			queue = append(queue, e.To)
		}
	}
	return added
}

// Waves orders changing nodes. For creates and updates a dependency runs first;
// for removals the order is reversed (the dependent goes first). Unchanged nodes
// pass ordering through without taking a wave. rank breaks ties inside a wave.
func (g *Graph) Waves(changing, removal map[resource.Address]bool, rank func(resource.Address) int) ([][]resource.Address, error) {
	all := g.Nodes()
	for a := range changing {
		if !g.nodes[a] {
			all = append(all, a)
		}
	}
	succ := map[resource.Address][]resource.Address{}
	indeg := map[resource.Address]int{}
	order := func(first, then resource.Address) {
		succ[first] = append(succ[first], then)
		indeg[then]++
	}
	for _, e := range g.Edges() {
		fromRm, toRm := removal[e.From], removal[e.To]
		switch {
		case !fromRm && !toRm:
			order(e.To, e.From)
		case fromRm && toRm:
			order(e.From, e.To)
		case !fromRm && e.Kind == Hard:
			order(e.To, e.From)
		}
	}
	var queue []resource.Address
	for _, a := range all {
		if indeg[a] == 0 {
			queue = append(queue, a)
		}
	}
	level := map[resource.Address]int{}
	done := 0
	for len(queue) > 0 {
		a := queue[0]
		queue = queue[1:]
		done++
		next := level[a]
		if changing[a] {
			next++
		}
		for _, s := range succ[a] {
			level[s] = max(level[s], next)
			if indeg[s]--; indeg[s] == 0 {
				queue = append(queue, s)
			}
		}
	}
	if done < len(all) {
		return nil, fmt.Errorf("execution order has a cycle (a removal and a creation depend on each other)")
	}
	var waves [][]resource.Address
	for a := range changing {
		for len(waves) <= level[a] {
			waves = append(waves, nil)
		}
		waves[level[a]] = append(waves[level[a]], a)
	}
	out := waves[:0]
	for _, w := range waves {
		if len(w) == 0 {
			continue
		}
		sort.Slice(w, func(i, j int) bool {
			if removal[w[i]] != removal[w[j]] {
				return !removal[w[i]]
			}
			if ri, rj := rank(w[i]), rank(w[j]); ri != rj {
				if removal[w[i]] {
					return ri > rj
				}
				return ri < rj
			}
			return w[i].String() < w[j].String()
		})
		out = append(out, w)
	}
	return out, nil
}
