// Package dconf manages GNOME settings through the dconf CLI, typed by the installed GSettings schemas.
package dconf

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"msw/internal/graph"
	"msw/internal/gvariant"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/ytree"
)

const Module = "dconf"

const (
	extPrefix    = "/org/gnome/shell/extensions/"
	extPkgPrefix = "gnome-shell-extension-"
	busEnv       = "DBUS_SESSION_BUS_ADDRESS"
)

// Data is one desired dconf key.
type Data struct {
	Dir   string
	Key   string
	Value *ytree.Node
	// Type is the GSettings type Value was encoded with; empty means inferred.
	Type string
	// Encoded is Value as GVariant text, set by Plan and refreshed by Precheck.
	Encoded string
}

type Mod struct {
	modules.Base
	// SchemaDirs lists the GSettings schema directories for a home dir; defaults to gvariant.DefaultSchemaDirs.
	SchemaDirs func(home string) []string
	// LookPath finds dconf when the runtime has no binary resolver; defaults to exec.LookPath.
	LookPath func(name string) (string, error)
	// Getenv and Stat find the session bus; they default to os.Getenv and os.Stat.
	Getenv func(string) string
	Stat   func(string) (fs.FileInfo, error)

	bin     string
	env     []string
	schemas *gvariant.Schemas
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankDconf }

// Addr returns the address of key in a dconf dir.
func Addr(dir, key string) resource.Address {
	return resource.Addr(Module, cleanDir(dir)+"/"+key)
}

func cleanDir(dir string) string {
	if t := strings.Trim(dir, "/"); t != "" {
		return "/" + t
	}
	return ""
}

func split(a resource.Address) (dir, key string) {
	i := strings.LastIndexByte(a.ID, '/')
	if i < 0 {
		return "", a.ID
	}
	return a.ID[:i], a.ID[i+1:]
}

func (m *Mod) getenv(k string) string {
	if m.Getenv != nil {
		return m.Getenv(k)
	}
	return os.Getenv(k)
}

func (m *Mod) binary(rt *modules.Runtime) (string, error) {
	if rt.Binary != nil {
		return rt.Binary("dconf")
	}
	if m.LookPath != nil {
		return m.LookPath("dconf")
	}
	return exec.LookPath("dconf")
}

func (m *Mod) sessionBus(rt *modules.Runtime) string {
	if b := rt.Facts.SessionBus; b != "" {
		return b
	}
	if b := m.getenv(busEnv); b != "" {
		return b
	}
	if rt.Facts.UID > 0 {
		stat := m.Stat
		if stat == nil {
			stat = os.Stat
		}
		p := "/run/user/" + strconv.Itoa(rt.Facts.UID) + "/bus"
		if _, err := stat(p); err == nil {
			return "unix:path=" + p
		}
	}
	return ""
}

func (m *Mod) Supported(rt *modules.Runtime) (bool, string) {
	if rt.Facts.OS != "linux" {
		return false, "no dconf on " + rt.Facts.OS
	}
	bin, err := m.binary(rt)
	if err != nil || bin == "" {
		return false, "dconf is not installed"
	}
	bus := m.sessionBus(rt)
	if bus == "" {
		return false, "no session bus"
	}
	m.bin, m.env = bin, nil
	if m.getenv(busEnv) != bus {
		m.env = []string{busEnv + "=" + bus}
	}
	return true, ""
}

func (m *Mod) cmd(ctx context.Context, rt *modules.Runtime, mutates bool, args ...string) (runner.Output, error) {
	bin := m.bin
	if bin == "" {
		bin = "dconf"
	}
	return rt.Cmd(ctx, runner.Cmd{Argv: append([]string{bin}, args...), Env: m.env, Mutates: mutates})
}

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil {
		return ds, nil
	}
	for _, dir := range sortedKeys(rt.Spec.Dconf) {
		keys := rt.Spec.Dconf[dir]
		for _, key := range sortedKeys(keys) {
			v := keys[key]
			// A key written as "sub/key" lives in the subdir, as dconf sees it.
			d, k := cleanDir(dir), key
			if i := strings.LastIndexByte(key, '/'); i >= 0 {
				d, k = cleanDir(dir+"/"+key[:i]), key[i+1:]
			}
			if k == "" {
				return nil, fmt.Errorf("dconf %s: empty key %q", dir, key)
			}
			r := &resource.Desired{Addr: Addr(d, k), Data: &Data{Dir: d, Key: k, Value: v}, Attrs: resource.Attrs{}, Sensitive: v.AnySensitive()}
			if v != nil {
				r.Pos = v.Pos
			}
			ds.Resources = append(ds.Resources, r)
		}
	}
	return ds, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func extension(dir string) string {
	rest, ok := strings.CutPrefix(dir+"/", extPrefix)
	if !ok {
		return ""
	}
	ext, _, _ := strings.Cut(rest, "/")
	return ext
}

func extPackage(ext string) resource.Address {
	return resource.Addr("packages.system", extPkgPrefix+ext)
}

func (m *Mod) Edges(_ *modules.Runtime, inv *modules.Inventory) []graph.Edge {
	var edges []graph.Edge
	for _, a := range inv.InModule(Module) {
		dir, _ := split(a)
		ext := extension(dir)
		if ext == "" {
			continue
		}
		if pkg := extPackage(ext); inv.Desired[pkg] != nil {
			edges = append(edges, graph.Edge{From: a, To: pkg, Kind: graph.Hard, Reason: "inferred: extension package"})
		}
	}
	return edges
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	byDir := map[string][]resource.Address{}
	for _, a := range q.Addrs {
		dir, _ := split(a)
		byDir[dir] = append(byDir[dir], a)
	}
	for _, dir := range sortedKeys(byDir) {
		keys, err := m.dump(ctx, rt, dir)
		if err != nil {
			return nil, err
		}
		for _, a := range byDir[dir] {
			_, key := split(a)
			v, ok := keys[key]
			if !ok {
				obs.Live[a] = &resource.Live{}
				continue
			}
			obs.Live[a] = &resource.Live{Exists: true, Attrs: resource.Attrs{"value": v}, Data: v}
		}
	}
	return obs, nil
}

// dump returns the keys set directly in dir: a dump's [/] section is the dumped dir itself.
func (m *Mod) dump(ctx context.Context, rt *modules.Runtime, dir string) (map[string]string, error) {
	out, err := m.cmd(ctx, rt, false, "dump", dir+"/")
	if err != nil {
		return nil, err
	}
	secs, err := gvariant.ParseDump(out.Stdout)
	if err != nil {
		return nil, fmt.Errorf("dconf dump %s/: %w", dir, err)
	}
	return secs["/"], nil
}

func liveValue(l *resource.Live) string {
	if l == nil || !l.Exists {
		return ""
	}
	s, _ := l.Data.(string)
	return s
}

// show renders GVariant text for plans and state, keeping the types its bare text would not imply.
func show(s string) string {
	if n, err := gvariant.NormalizeAs(s, ""); err == nil {
		return n
	}
	return strings.TrimSpace(s)
}

// sameValue compares by value and type when the schema types the key, and by value alone when the type is unknown.
func sameValue(a, b, typ string) bool {
	if typ == "" {
		return gvariant.Equal(a, b)
	}
	return gvariant.EqualAs(a, b, typ)
}

func previous(st resource.Attrs) (string, bool) {
	if _, ok := st["previous"]; !ok {
		return "", false
	}
	return st.String("previous"), true
}

// record keeps previous as dconf printed it: Normalize drops the type annotations a restore needs.
func record(st resource.Attrs, inState bool, live *resource.Live, encoded string) resource.Attrs {
	out := resource.Attrs{"value": show(encoded)}
	if inState {
		if p, ok := previous(st); ok {
			out["previous"] = p
		}
		return out
	}
	if live != nil && live.Exists {
		out["previous"] = liveValue(live)
	}
	return out
}

func (m *Mod) Plan(_ context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	cur := liveValue(it.Live)
	if it.Desired == nil {
		return planRemoval(it, cur), nil
	}
	d := it.Desired.Data.(*Data)
	if it.Desired.Sensitive {
		return nil, errors.New("sensitive values are not allowed in dconf: dconf write takes the value on its command line")
	}
	typ, deferred, err := m.typeFor(rt, d, true)
	if err != nil {
		return nil, err
	}
	enc, err := gvariant.Encode(d.Value, typ)
	if err != nil {
		return nil, err
	}
	want, err := gvariant.NormalizeAs(enc, typ)
	if err != nil {
		return nil, fmt.Errorf("invalid GVariant %q: %w", enc, err)
	}
	d.Type, d.Encoded = typ, enc
	live := it.Live.Exists
	equal := live && sameValue(enc, cur, typ)
	var diff []resource.AttrDiff
	if live && !equal {
		diff = append(diff, resource.AttrDiff{Name: "value", Old: show(cur), New: want})
	}
	c := modules.ThreeWay(it, equal, diff)
	if deferred != "" && c.Action != resource.Noop {
		c.Deferred = append(c.Deferred, deferred)
	}
	switch c.Action {
	case resource.Create:
		c.Label, c.Detail = "set", "default -> "+want
	case resource.Recreate:
		c.Label, c.Detail = "set", "default -> "+want+" ("+c.Reason+")"
	case resource.Update:
		c.Detail = show(cur) + " -> " + want
		if sv := it.State.String("value"); it.InState && sv != "" && !sameValue(sv, cur, typ) {
			c.Drift = true
		}
	case resource.Adopt:
		c.Detail = "already " + want
		c.NewState = record(it.State, false, it.Live, enc)
	case resource.Noop:
		if it.InState {
			c.NewState = record(it.State, true, it.Live, enc)
		}
	}
	return c, nil
}

func planRemoval(it *modules.PlanItem, cur string) *resource.Change {
	c := modules.ThreeWay(it, true, nil)
	prev, hasPrev := previous(it.State)
	switch c.Action {
	case resource.Delete:
		switch {
		case hasPrev && gvariant.EqualAs(prev, cur, ""):
			c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
			c.Detail = "removed from spec, already at its previous value"
		case hasPrev:
			c.Label, c.Detail = "restore", show(cur)+" -> "+show(prev)
		default:
			c.Label, c.Detail = "reset", show(cur)+" -> default"
		}
	}
	return c
}

func (m *Mod) schemaSet(rt *modules.Runtime) *gvariant.Schemas {
	if m.schemas == nil {
		m.loadSchemas(rt)
	}
	return m.schemas
}

func (m *Mod) loadSchemas(rt *modules.Runtime) {
	var dirs []string
	if m.SchemaDirs != nil {
		dirs = m.SchemaDirs(rt.Facts.Home)
	} else {
		dirs = gvariant.DefaultSchemaDirs(rt.Facts.Home, m.getenv)
	}
	s, err := gvariant.LoadSchemas(dirs)
	if err != nil && rt.Log != nil {
		rt.Log.Warn("some GSettings schemas could not be read", "err", err)
	}
	m.schemas = s
}

func pendingExtension(rt *modules.Runtime, dir string) (resource.Address, bool) {
	ext := extension(dir)
	if ext == "" {
		return resource.Address{}, false
	}
	pkg := extPackage(ext)
	c := rt.Pending(pkg)
	return pkg, c != nil && (c.Action == resource.Create || c.Action == resource.Recreate)
}

func (m *Mod) typeFor(rt *modules.Runtime, d *Data, allowDefer bool) (typ, deferred string, err error) {
	s := m.schemaSet(rt)
	typ, keyKnown, dirKnown := s.Lookup(d.Dir, d.Key)
	if keyKnown {
		return typ, "", nil
	}
	if allowDefer {
		if pkg, ok := pendingExtension(rt, d.Dir); ok {
			return "", "GSettings schema from " + pkg.String(), nil
		}
	}
	if dirKnown {
		return "", "", unknownKey(s, d.Dir, d.Key)
	}
	if i := strings.LastIndexByte(d.Dir, '/'); i >= 0 {
		parent, seg := d.Dir[:i], d.Dir[i+1:]
		if _, isKey, _ := s.Lookup(parent, seg); isKey {
			msg := fmt.Sprintf("%s is not a dconf dir: %q is a key in %s", d.Dir, seg, parent)
			if _, ok, _ := s.Lookup(parent, d.Key); ok {
				msg += "\n    hint: did you mean " + Addr(parent, d.Key).String() + "?"
			}
			return "", "", errors.New(msg)
		}
	}
	return "", "", nil
}

func unknownKey(s *gvariant.Schemas, dir, key string) error {
	msg := fmt.Sprintf("unknown key %q: the GSettings schema for %s/ does not declare it", key, dir)
	if c := closeKey(s, dir, key); c != "" {
		msg += "\n    hint: did you mean " + Addr(dir, c).String() + "?"
	} else if i := strings.LastIndexByte(dir, '/'); i >= 0 {
		if _, ok, _ := s.Lookup(dir[:i], key); ok {
			msg += "\n    hint: did you mean " + Addr(dir[:i], key).String() + "?"
		}
	}
	return errors.New(msg)
}

// closeKey finds the declared key nearest to key (edit distance at most 2, or a third of its length).
func closeKey(s *gvariant.Schemas, dir, key string) string {
	norm := strings.ToLower(strings.ReplaceAll(key, "_", "-"))
	best, bestD := "", max(2, len(key)/3)+1
	for _, c := range s.Keys(dir) {
		if c == key {
			continue
		}
		if c == norm {
			return c
		}
		if d := editDistance(norm, c); d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

func (m *Mod) Precheck(_ context.Context, rt *modules.Runtime, c *resource.Change) error {
	if c.Desired == nil {
		return nil
	}
	d, ok := c.Desired.Data.(*Data)
	if !ok {
		return nil
	}
	if _, known, _ := m.schemaSet(rt).Lookup(d.Dir, d.Key); !known {
		m.loadSchemas(rt)
	}
	typ, _, err := m.typeFor(rt, d, false)
	if err != nil {
		return err
	}
	enc, err := gvariant.Encode(d.Value, typ)
	if err != nil {
		return err
	}
	d.Type, d.Encoded = typ, enc
	return nil
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		out = append(out, m.apply(ctx, rt, c))
	}
	return out
}

func (m *Mod) apply(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	dir, key := split(c.Addr)
	path := dir + "/" + key
	fail := func(err error) resource.Result { return resource.Result{Addr: c.Addr, Err: err} }
	switch c.Action {
	case resource.Create, resource.Recreate, resource.Update:
		d := c.Desired.Data.(*Data)
		if _, err := m.cmd(ctx, rt, true, "write", path, d.Encoded); err != nil {
			return fail(err)
		}
		return modules.OK(c, record(c.State, c.State != nil, c.Live, d.Encoded))
	case resource.Adopt:
		return modules.OK(c, c.NewState)
	case resource.Delete, resource.Remove:
		var err error
		if prev, ok := previous(c.State); ok && c.Action == resource.Delete {
			_, err = m.cmd(ctx, rt, true, "write", path, prev)
		} else {
			_, err = m.cmd(ctx, rt, true, "reset", path)
		}
		if err != nil {
			return fail(err)
		}
	}
	return modules.OK(c, nil)
}

// Validate checks keys and value types against the installed GSettings schemas without reading dconf.
func (m *Mod) Validate(rt *modules.Runtime) []error {
	ds, err := m.Desired(rt)
	if err != nil {
		return []error{err}
	}
	s := m.schemaSet(rt)
	var errs []error
	for _, d := range ds.Resources {
		data, ok := d.Data.(*Data)
		if !ok {
			continue
		}
		if extension(data.Dir) != "" {
			if _, _, dirKnown := s.Lookup(data.Dir, data.Key); !dirKnown {
				continue
			}
		}
		typ, _, err := m.typeFor(rt, data, false)
		if err == nil {
			_, err = gvariant.Encode(data.Value, typ)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Addr, err))
		}
	}
	return errs
}
