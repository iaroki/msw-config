// Package resource holds addresses, selectors and the change model shared by modules and the engine.
package resource

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"msw/internal/ytree"
)

// Address identifies one managed thing: <module>:<id>.
type Address struct {
	Module string
	ID     string
}

func (a Address) String() string { return a.Module + ":" + a.ID }

func (a Address) IsZero() bool { return a.Module == "" }

func Addr(module, id string) Address { return Address{Module: module, ID: id} }

func ParseAddress(s string) (Address, error) {
	m, id, ok := strings.Cut(s, ":")
	if !ok || m == "" || id == "" {
		return Address{}, fmt.Errorf("%q is not an address (module:id)", s)
	}
	return Address{Module: m, ID: id}, nil
}

func SortAddresses(as []Address) {
	sort.Slice(as, func(i, j int) bool {
		if as[i].Module != as[j].Module {
			return as[i].Module < as[j].Module
		}
		return as[i].ID < as[j].ID
	})
}

// Selector matches addresses: a module prefix ("packages"), an address, or an address glob.
type Selector struct {
	Raw    string
	Module string
	id     *regexp.Regexp
	exact  string
}

func ParseSelector(s string) (Selector, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Selector{}, fmt.Errorf("empty selector")
	}
	m, id, hasID := strings.Cut(s, ":")
	if m == "" {
		return Selector{}, fmt.Errorf("selector %q has an empty module", s)
	}
	sel := Selector{Raw: s, Module: m}
	if !hasID {
		return sel, nil
	}
	if id == "" {
		return Selector{}, fmt.Errorf("selector %q has an empty id", s)
	}
	if strings.ContainsAny(id, "*?[") {
		re, err := GlobRegexp(id)
		if err != nil {
			return Selector{}, fmt.Errorf("selector %q: %w", s, err)
		}
		sel.id = re
		return sel, nil
	}
	sel.exact = id
	return sel, nil
}

func MustSelector(s string) Selector {
	sel, err := ParseSelector(s)
	if err != nil {
		panic(err)
	}
	return sel
}

// ModuleMatch reports whether module m is selected by prefix p at a dot boundary.
func ModuleMatch(p, m string) bool {
	return m == p || strings.HasPrefix(m, p+".")
}

func (s Selector) Match(a Address) bool {
	if s.IsModule() {
		return ModuleMatch(s.Module, a.Module)
	}
	if a.Module != s.Module {
		return false
	}
	if s.id != nil {
		return s.id.MatchString(a.ID)
	}
	return a.ID == s.exact
}

// IsModule reports a selector that names whole modules, without an id.
func (s Selector) IsModule() bool { return s.id == nil && s.exact == "" }

func (s Selector) String() string { return s.Raw }

// GlobRegexp compiles a glob where * matches any run of characters, including "/".
func GlobRegexp(g string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(g); i++ {
		c := g[i]
		switch c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			j := strings.IndexByte(g[i:], ']')
			if j < 0 {
				return nil, fmt.Errorf("unterminated [ in %q", g)
			}
			cls := g[i+1 : i+j]
			if strings.HasPrefix(cls, "!") {
				cls = "^" + cls[1:]
			}
			b.WriteString("[" + cls + "]")
			i += j
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// Selectors is a list that matches when any member matches; empty matches everything.
type Selectors []Selector

func ParseSelectors(ss []string) (Selectors, error) {
	var out Selectors
	for _, s := range ss {
		for part := range strings.SplitSeq(s, ",") {
			if strings.TrimSpace(part) == "" {
				continue
			}
			sel, err := ParseSelector(part)
			if err != nil {
				return nil, err
			}
			out = append(out, sel)
		}
	}
	return out, nil
}

func (ss Selectors) MatchAny(a Address) bool {
	for _, s := range ss {
		if s.Match(a) {
			return true
		}
	}
	return false
}

// MatchModule reports whether any selector names module m or a parent module of it.
func (ss Selectors) MatchModule(m string) bool {
	for _, s := range ss {
		if ModuleMatch(s.Module, m) {
			return true
		}
	}
	return false
}

// Attrs are a resource's recorded attributes, as stored in state.
type Attrs map[string]any

func (a Attrs) String(k string) string {
	if a == nil {
		return ""
	}
	switch v := a[k].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

func (a Attrs) Bool(k string) bool {
	if a == nil {
		return false
	}
	b, _ := a[k].(bool)
	return b
}

func (a Attrs) Map(k string) Attrs {
	if a == nil {
		return nil
	}
	switch v := a[k].(type) {
	case Attrs:
		return v
	case map[string]any:
		return Attrs(v)
	}
	return nil
}

func (a Attrs) Clone() Attrs {
	if a == nil {
		return nil
	}
	c := make(Attrs, len(a))
	for k, v := range a {
		if m, ok := v.(map[string]any); ok {
			c[k] = map[string]any(Attrs(m).Clone())
			continue
		}
		if m, ok := v.(Attrs); ok {
			c[k] = map[string]any(m.Clone())
			continue
		}
		c[k] = v
	}
	return c
}

// Desired is one resource the spec wants.
type Desired struct {
	Addr Address
	// Attrs are shown in plans and compared by default.
	Attrs Attrs
	// Data is module-specific.
	Data      any
	Requires  []Address
	Implicit  bool
	Pos       ytree.Pos
	Sensitive bool
	// Unknown is set when the desired value cannot be computed (missing decryption key).
	Unknown bool
}

// Absent is an explicit absence from a remove: list, possibly a glob.
type Absent struct {
	Module  string
	Pattern string
	Pos     ytree.Pos
}

// Live is an observed resource.
type Live struct {
	Exists bool
	Attrs  Attrs
	Data   any
}

type Action string

const (
	Noop     Action = "noop"
	Create   Action = "create"
	Adopt    Action = "adopt"
	Update   Action = "update"
	Recreate Action = "recreate"
	Delete   Action = "delete"
	Forget   Action = "forget"
	Remove   Action = "remove"
)

// IsRemoval reports actions that take something away from the system.
func (a Action) IsRemoval() bool { return a == Delete || a == Remove }

type AttrDiff struct {
	Name      string
	Old, New  string
	Sensitive bool
}

// Change is one planned action.
type Change struct {
	Addr    Address
	Action  Action
	Desired *Desired
	Live    *Live
	State   Attrs
	Diff    []AttrDiff
	// Label is the verb shown in the plan (install, enable+start, adopt, ...).
	Label string
	// Detail is the short explanation column.
	Detail string
	Notes  []string
	// Preview is a multi-line view of the change, such as a file diff; shown under the change line.
	Preview string
	Reason  string
	// Dependency marks a change pulled in by a selected resource.
	Dependency bool
	Drift      bool
	Downgrade  bool
	// Conflict marks a file whose source and live content both changed.
	Conflict bool
	// Collateral lists packages a removal also takes away.
	Collateral []string
	// Blocked is set by a safety rail; such changes never run.
	Blocked string
	// Deferred checks run again right before the change applies.
	Deferred []string
	// StateOnly changes write state without touching the system.
	StateOnly bool
	Sensitive bool
	// NewState is the record an adopt writes, or a no-op refreshes (recorded versions).
	NewState Attrs
}

// Result is the outcome of applying one change.
// A successful delete, remove or forget drops the state entry.
type Result struct {
	Addr Address
	Err  error
	// State is the new state record. It is written even with Err, so a change that failed
	// part-way records what it did (a backup taken, the unit state before msw touched it).
	State Attrs
	// Forget drops the state entry.
	Forget bool
	// Skipped explains why the change did not run.
	Skipped string
	Notes   []string
}
