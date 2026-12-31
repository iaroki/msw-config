// Package modules defines the module contract and the per-run runtime shared by all modules.
package modules

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"

	"msw/internal/config"
	"msw/internal/facts"
	"msw/internal/graph"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/state"
)

// Ranks order modules inside a wave.
const (
	RankSystem = iota * 10
	RankRepos
	RankPackagesSystem
	RankPackagesBrew
	RankPackagesFlatpak
	RankDownloads
	RankGit
	RankUsers
	RankFiles
	RankEdits
	RankServices
	RankDconf
	RankScripts
)

type Module interface {
	// Name is the main address module, e.g. "packages.system".
	Name() string
	// Owns lists every address module handled, e.g. "packages.brew" and "packages.brew.tap".
	Owns() []string
	Rank() int
	Supported(rt *Runtime) (ok bool, reason string)
	Desired(rt *Runtime) (*DesiredSet, error)
	// Inject builds an implicit resource another module needs (flatpak needs packages.system:flatpak).
	Inject(rt *Runtime, a resource.Address) (*resource.Desired, error)
	// Edges returns dependencies of this module's resources (rules and inference).
	Edges(rt *Runtime, inv *Inventory) []graph.Edge
	Observe(ctx context.Context, rt *Runtime, q *Query) (*Observation, error)
	Plan(ctx context.Context, rt *Runtime, it *PlanItem) (*resource.Change, error)
	// Preflight inspects planned changes as a batch (collateral removal, version resolution).
	Preflight(ctx context.Context, rt *Runtime, cs []*resource.Change) error
	// Precheck re-runs deferred checks right before a change applies.
	Precheck(ctx context.Context, rt *Runtime, c *resource.Change) error
	Apply(ctx context.Context, rt *Runtime, cs []*resource.Change) []resource.Result
}

// Upgrader is a package module that msw update upgrades.
// An upgrader whose resources live in state records the new versions in rt.State itself.
type Upgrader interface {
	// Upgrade upgrades the named packages, or every package when names is empty; pinned and held packages stay.
	Upgrade(ctx context.Context, rt *Runtime, names []string) error
}

// PrivilegedUpgrader reports whether an upgrade needs root.
type PrivilegedUpgrader interface {
	UpgradeNeedsPrivilege(rt *Runtime, names []string) bool
}

// RunsLast marks a module whose resources without explicit requires run after everything else in the run.
type RunsLast interface {
	RunsLast()
	// Explicit reports whether a desired resource orders itself with requires.
	Explicit(d *resource.Desired) bool
}

// PrivilegeChecker tells whether a desired or recorded resource of the module needs root.
type PrivilegeChecker interface {
	NeedsPrivilege(rt *Runtime, d *resource.Desired, st resource.Attrs) bool
}

// Injection asks another module for an implicit resource.
type Injection struct {
	Addr   resource.Address
	Reason string
	// From is the resource that needs it; an edge From -> Addr is added.
	From resource.Address
}

type DesiredSet struct {
	Resources  []*resource.Desired
	Absents    []resource.Absent
	Injections []Injection
	// Exclusive lists address modules whose unmanaged live resources are removed.
	Exclusive []string
}

// Inventory is everything known before observation: desired resources and state.
type Inventory struct {
	Desired map[resource.Address]*resource.Desired
	State   map[resource.Address]resource.Attrs
}

func (inv *Inventory) Has(a resource.Address) bool {
	_, d := inv.Desired[a]
	_, s := inv.State[a]
	return d || s
}

// InModule lists desired and state addresses of an address module, sorted.
func (inv *Inventory) InModule(module string) []resource.Address {
	seen := map[resource.Address]bool{}
	for a := range inv.Desired {
		if a.Module == module {
			seen[a] = true
		}
	}
	for a := range inv.State {
		if a.Module == module {
			seen[a] = true
		}
	}
	out := make([]resource.Address, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	resource.SortAddresses(out)
	return out
}

// Query is what a module must observe.
type Query struct {
	Addrs    []resource.Address
	Patterns []resource.Absent
	// Enumerate asks for every live resource (exclusive mode, import).
	Enumerate bool
}

type Observation struct {
	Live map[resource.Address]*resource.Live
	// Present lists every live resource the module can enumerate; used to expand remove: globs.
	Present []resource.Address
}

// PlanItem is one address with its three sides.
type PlanItem struct {
	Addr    resource.Address
	Desired *resource.Desired
	State   resource.Attrs
	InState bool
	Live    *resource.Live
	// Absent marks an explicit removal from a remove: list.
	Absent bool
}

type Prompter interface {
	Confirm(msg string, def bool) (bool, error)
	Choose(msg string, options []string, def string) (string, error)
}

type Options struct {
	DryRun          bool
	Interactive     bool
	AllowDowngrade  bool
	AllowCollateral bool
	OnConflict      string
	SkipSensitive   bool
	ShowSensitive   bool
	Diff            bool
	FailFast        bool
	AllowRoot       bool
	Offline         bool
	Prompt          Prompter
}

// Secrets is the subset of secret handling modules need.
type Secrets interface {
	IsSops(path string, data []byte) bool
	DecryptFile(path string, data []byte) ([]byte, error)
	HMAC(data []byte) (string, bool)
	AddSensitive(s string)
}

type Runtime struct {
	Facts   facts.Facts
	Spec    *spec.Spec
	Config  *config.Config
	Run     runner.Runner
	Log     *slog.Logger
	State   *state.State
	Opts    Options
	Secrets Secrets
	HTTP    *http.Client
	// Binary resolves an executable through config binaries and PATH.
	Binary func(name string) (string, error)
	// Materialize fetches a remote file source to disk if needed.
	Materialize func(ctx context.Context, loc spec.Loc) error
	// Hold, when set, hides the progress line while a module talks to the user.
	Hold func() (release func())
	// StateDir holds msw's private per-machine data (backups, generations).
	StateDir string
	// StatePath is the state file of the spec being applied.
	StatePath string
	// Generation, during a rollback, holds the resources recorded by the generation being restored.
	Generation map[resource.Address]resource.Attrs
	// Origin maps a path inside a generation export back to where it was recorded; nil outside rollbacks.
	Origin func(string) string

	mu       sync.Mutex
	shared   map[string]any
	notices  []string
	handlers []Handler
	pending  map[resource.Address]*resource.Change
}

// Handler is a command to run after a wave (files on_change).
type Handler struct {
	Cmd    string
	Sudo   bool
	Source resource.Address
}

func (rt *Runtime) SetShared(k string, v any) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.shared == nil {
		rt.shared = map[string]any{}
	}
	rt.shared[k] = v
}

func (rt *Runtime) Shared(k string) any {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.shared[k]
}

func (rt *Runtime) Notice(format string, args ...any) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	msg := fmt.Sprintf(format, args...)
	for _, n := range rt.notices {
		if n == msg {
			return
		}
	}
	rt.notices = append(rt.notices, msg)
}

func (rt *Runtime) Notices() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]string(nil), rt.notices...)
}

// TakeNotices returns the notices so far and clears them, so plan-time notices are shown once with the plan.
func (rt *Runtime) TakeNotices() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	n := rt.notices
	rt.notices = nil
	return n
}

func (rt *Runtime) AddHandler(h Handler) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, x := range rt.handlers {
		if x.Cmd == h.Cmd && x.Sudo == h.Sudo {
			return
		}
	}
	rt.handlers = append(rt.handlers, h)
}

// TakeHandlers returns and clears queued handlers.
func (rt *Runtime) TakeHandlers() []Handler {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	h := rt.handlers
	rt.handlers = nil
	return h
}

// SetPending records a planned change so later modules can see it.
func (rt *Runtime) SetPending(c *resource.Change) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.pending == nil {
		rt.pending = map[resource.Address]*resource.Change{}
	}
	rt.pending[c.Addr] = c
}

// Pending returns the planned change for an address, if any.
func (rt *Runtime) Pending(a resource.Address) *resource.Change {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.pending[a]
}

// WillProvide reports whether the run creates or updates a, so what a provides will exist at apply time.
// Without a planned change (prechecks before the plan is known), a desired resource counts.
func (rt *Runtime) WillProvide(inv *Inventory, a resource.Address) bool {
	c := rt.Pending(a)
	if c == nil {
		return inv != nil && inv.Desired[a] != nil
	}
	switch c.Action {
	case resource.Create, resource.Recreate, resource.Update:
		return true
	}
	return false
}

// Cmd runs a command through the runner.
func (rt *Runtime) Cmd(ctx context.Context, c runner.Cmd) (runner.Output, error) {
	return rt.Run.Run(ctx, c)
}

// Base gives default implementations for optional hooks.
type Base struct{}

func (Base) Supported(*Runtime) (bool, string) { return true, "" }
func (Base) Inject(_ *Runtime, a resource.Address) (*resource.Desired, error) {
	return nil, fmt.Errorf("%s cannot be added implicitly", a)
}
func (Base) Edges(*Runtime, *Inventory) []graph.Edge { return nil }
func (Base) Preflight(context.Context, *Runtime, []*resource.Change) error {
	return nil
}
func (Base) Precheck(context.Context, *Runtime, *resource.Change) error { return nil }

// ThreeWay applies the spec/state/live action table. equal compares desired with live.
func ThreeWay(it *PlanItem, equal bool, diff []resource.AttrDiff) *resource.Change {
	c := &resource.Change{Addr: it.Addr, Desired: it.Desired, Live: it.Live, State: it.State, Diff: diff}
	live := it.Live != nil && it.Live.Exists
	switch {
	case it.Absent:
		if live {
			c.Action, c.Label, c.Reason = resource.Remove, "remove", "listed in remove"
		} else {
			c.Action = resource.Noop
		}
	case it.Desired != nil && !it.InState:
		switch {
		case !live:
			c.Action, c.Label = resource.Create, "create"
		case equal:
			c.Action, c.Label, c.Detail, c.StateOnly = resource.Adopt, "adopt", "already present", true
		default:
			c.Action, c.Label = resource.Update, "adopt+update"
		}
	case it.Desired != nil && it.InState:
		switch {
		case !live:
			c.Action, c.Label, c.Drift, c.Reason = resource.Recreate, "recreate", true, "drift: missing on system"
		case !equal:
			c.Action, c.Label = resource.Update, "update"
		default:
			c.Action = resource.Noop
		}
	case it.Desired == nil && it.InState:
		if live {
			c.Action, c.Label, c.Reason = resource.Delete, "delete", "removed from spec"
		} else {
			c.Action, c.Label, c.StateOnly, c.Reason = resource.Forget, "forget", true, "removed from spec, already gone"
		}
	default:
		c.Action = resource.Noop
	}
	return c
}

// AbsentReason says why an absent id is removed: "listed in remove" when an entry of the remove: list names
// or matches it, else "not in spec (exclusive)". byName reports an entry that is exactly id, not a glob.
func AbsentReason(remove []string, id string) (reason string, byName bool) {
	reason = "not in spec (exclusive)"
	for _, r := range remove {
		if r == id {
			return "listed in remove", true
		}
		if re, err := resource.GlobRegexp(r); err == nil && re.MatchString(id) {
			reason = "listed in remove"
		}
	}
	return reason, false
}

// SortChanges orders changes by address.
func SortChanges(cs []*resource.Change) {
	sort.Slice(cs, func(i, j int) bool { return cs[i].Addr.String() < cs[j].Addr.String() })
}

// ParseRequires turns requires: entries into addresses.
func ParseRequires(rs []string) ([]resource.Address, error) {
	var out []resource.Address
	for _, r := range rs {
		a, err := resource.ParseAddress(r)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// OK builds a successful result.
func OK(c *resource.Change, st resource.Attrs) resource.Result {
	return resource.Result{Addr: c.Addr, State: st}
}

// Forgotten builds a result that drops the state entry.
func Forgotten(c *resource.Change) resource.Result {
	return resource.Result{Addr: c.Addr, Forget: true}
}
