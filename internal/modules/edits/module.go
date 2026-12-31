// Package edits changes parts of files msw does not own: keys in ini, kv, toml and json files, marked blocks and single lines.
package edits

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/resource"
	"msw/internal/spec"
	"msw/internal/textedit"
	"msw/internal/ytree"
)

const Module = "edits"

// Resource kinds.
const (
	KindKey   = "key"
	KindUnset = "unset"
	KindBlock = "block"
	KindLine  = "line"
	KindMatch = "match"
	KindMode  = "mode"
)

// Data is one managed part of a file.
type Data struct {
	Dest     string
	Path     string
	Format   textedit.Format
	Opts     textedit.Options
	System   bool
	Mode     string
	OnChange string

	Kind  string
	Key   []string
	Value *ytree.Node
	// Text is the rendered value, block body or line.
	Text      string
	Name      string
	Match     string
	Sensitive bool
}

type Mod struct {
	modules.Base

	fs   fsx.Inspector
	want map[resource.Address]*Data
}

func New() *Mod { return &Mod{} }

var secretKeyRe = regexp.MustCompile(`(?i)pass(word|wd|phrase)?|token|secret|auth|credential|api[_-]?key|private[_-]?key`)

// private reports whether the value an edit replaces may be a secret the spec never held: it is then kept in a
// 0600 backup outside the repo, state records only its HMAC, and plans hide it.
func private(d *Data) bool {
	if d.Sensitive || d.Kind == KindUnset || d.Kind == KindMatch {
		return true
	}
	return secretKeyRe.MatchString(strings.Join(d.Key, "/"))
}

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankEdits }

// Pointer escapes a key path as a JSON pointer.
func Pointer(path []string) string {
	r := strings.NewReplacer("~", "~0", "/", "~1")
	var b strings.Builder
	for _, s := range path {
		b.WriteString("/" + r.Replace(s))
	}
	return b.String()
}

func parsePointer(p string) []string {
	r := strings.NewReplacer("~1", "/", "~0", "~")
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i, s := range segs {
		segs[i] = r.Replace(s)
	}
	return segs
}

// UnsetPath reads an unset entry: a literal key for kv, a path split on / (with ~1 for a literal /) otherwise.
func UnsetPath(f textedit.Format, u string) []string {
	if f == textedit.KV {
		return []string{u}
	}
	return parsePointer(u)
}

func isSystem(rt *modules.Runtime, dest string) bool {
	if fsx.IsUserDest(dest) {
		return false
	}
	home := rt.Facts.Home
	return home == "" || !strings.HasPrefix(filepath.Clean(dest)+"/", filepath.Clean(home)+"/")
}

func scopeOf(system bool) string {
	if system {
		return "system"
	}
	return "user"
}

func optionsOf(e spec.Edit) textedit.Options {
	return textedit.Options{Separator: e.Separator, IgnoreCase: e.IgnoreCase, Occurrence: e.Occurrence, InsertBefore: e.InsertBefore, Comment: e.Comment}
}

func addrOf(dest, sel string) resource.Address { return resource.Addr(Module, dest+"#"+sel) }

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	m.want = map[resource.Address]*Data{}
	if rt.Spec == nil {
		return ds, nil
	}
	for _, dest := range slices.Sorted(maps.Keys(rt.Spec.Edits)) {
		e := rt.Spec.Edits[dest]
		reqs, err := modules.ParseRequires(e.Requires)
		if err != nil {
			return nil, fmt.Errorf("edits.%s: %w", dest, err)
		}
		clean := fsx.CleanDest(dest)
		base := Data{Dest: clean, Path: fsx.ExpandHome(rt, clean), Format: textedit.Format(spec.EditFormat(dest, e)), Opts: optionsOf(e), System: isSystem(rt, clean), Mode: e.Mode, OnChange: e.OnChange}
		add := func(sel string, d Data) error {
			a := addrOf(clean, sel)
			if m.want[a] != nil {
				return fmt.Errorf("edits.%s: %s is managed twice", dest, sel)
			}
			m.want[a] = &d
			if d.Sensitive && rt.Secrets != nil && d.Text != "" {
				rt.Secrets.AddSensitive(d.Text)
			}
			ds.Resources = append(ds.Resources, &resource.Desired{
				Addr:      a,
				Attrs:     resource.Attrs{"scope": scopeOf(d.System)},
				Data:      &d,
				Requires:  reqs,
				Pos:       e.Pos,
				Sensitive: d.Sensitive,
				Unknown:   d.Sensitive && spec.IsUnknownValue(d.Text),
			})
			return nil
		}
		if e.Set != nil {
			paths, nodes, err := leaves(base.Format, e.Set)
			if err != nil {
				return nil, fmt.Errorf("edits.%s: %w", dest, err)
			}
			for i, p := range paths {
				text, err := textedit.Render(base.Format, nodes[i])
				if err != nil {
					return nil, fmt.Errorf("edits.%s: %s: %w", dest, strings.Join(p, "."), err)
				}
				d := base
				d.Kind, d.Key, d.Value, d.Text, d.Sensitive = KindKey, p, nodes[i], text, nodes[i].AnySensitive()
				if err := add(Pointer(p), d); err != nil {
					return nil, err
				}
			}
		}
		for _, u := range e.Unset {
			d := base
			d.Kind, d.Key = KindUnset, UnsetPath(base.Format, u)
			if err := add(Pointer(d.Key), d); err != nil {
				return nil, err
			}
		}
		for _, name := range slices.Sorted(maps.Keys(e.Blocks)) {
			d := base
			d.Kind, d.Name, d.Text = KindBlock, name, e.Blocks[name]
			if e.Node != nil {
				d.Sensitive = e.Node.Lookup("blocks", name).AnySensitive()
			}
			if err := add("block:"+name, d); err != nil {
				return nil, err
			}
		}
		for _, l := range e.Lines {
			d := base
			d.Kind, d.Text, d.Sensitive = KindLine, l.Line, l.Sensitive
			sel := "line:" + l.Line
			if l.Match != "" {
				d.Kind, d.Match, sel = KindMatch, l.Match, "match:"+l.Match
			}
			if err := add(sel, d); err != nil {
				return nil, err
			}
		}
		if e.Mode != "" {
			d := base
			d.Kind, d.Text = KindMode, e.Mode
			if err := add("mode", d); err != nil {
				return nil, err
			}
		}
	}
	return ds, nil
}

// leaves lists the values set: maps nest as sections (ini), tables (toml) or objects (json).
func leaves(f textedit.Format, n *ytree.Node) ([][]string, []*ytree.Node, error) {
	var paths [][]string
	var nodes []*ytree.Node
	var walk func(prefix []string, n *ytree.Node) error
	walk = func(prefix []string, n *ytree.Node) error {
		for _, en := range n.Entries {
			p := append(slices.Clone(prefix), en.Key)
			v := en.Value
			nest := v.IsMap() && len(v.Entries) > 0
			switch f {
			case textedit.INI:
				if v.IsMap() && len(prefix) > 0 {
					return fmt.Errorf("%s: ini sections hold keys, not nested maps", strings.Join(p, "."))
				}
				nest = v.IsMap()
			case textedit.KV:
				if v.IsMap() {
					return fmt.Errorf("%s: kv files are flat; values cannot be maps", strings.Join(p, "."))
				}
			}
			if nest {
				if err := walk(p, v); err != nil {
					return err
				}
				continue
			}
			paths, nodes = append(paths, p), append(nodes, v)
		}
		return nil
	}
	return paths, nodes, walk(nil, n)
}

// fromState rebuilds what a resource managed from its address and state, after it left the spec.
func fromState(rt *modules.Runtime, a resource.Address, st resource.Attrs) *Data {
	dest, sel, _ := strings.Cut(a.ID, "#")
	d := &Data{
		Dest: dest, Path: fsx.ExpandHome(rt, dest), Format: textedit.Format(st.String("format")),
		Opts:   textedit.Options{Separator: st.String("separator"), IgnoreCase: st.Bool("ignore_case"), Occurrence: st.String("occurrence"), InsertBefore: st.String("insert_before"), Comment: st.String("comment")},
		System: st.String("scope") == "system", OnChange: st.String("on_change"), Kind: st.String("kind"), Sensitive: st.Bool("sensitive"),
	}
	switch {
	case strings.HasPrefix(sel, "/"):
		d.Key = parsePointer(sel)
	case strings.HasPrefix(sel, "block:"):
		d.Name = strings.TrimPrefix(sel, "block:")
	case strings.HasPrefix(sel, "line:"):
		d.Text = strings.TrimPrefix(sel, "line:")
	case strings.HasPrefix(sel, "match:"):
		d.Match = strings.TrimPrefix(sel, "match:")
	}
	return d
}

func (m *Mod) dataFor(rt *modules.Runtime, a resource.Address) *Data {
	if d := m.want[a]; d != nil {
		return d
	}
	st, _ := rt.State.Get(a)
	return fromState(rt, a, st)
}

// file is a dest as read for a plan or an apply.
type file struct {
	// Path is where reads and writes go: the dest, or the target of a user-scope symlink.
	Path    string
	Exists  bool
	Mode    uint32
	Owner   string
	Group   string
	Content []byte
	Blocked string
}

func (m *Mod) read(ctx context.Context, rt *modules.Runtime, d *Data) (*file, error) {
	lf, err := m.fs.Inspect(ctx, rt, d.Path, d.System, true)
	if err != nil {
		return nil, err
	}
	f := &file{Path: d.Path}
	switch {
	case lf.Link && d.System:
		f.Blocked = d.Dest + " is a symlink; edit its target"
		return f, nil
	case lf.Link:
		target, err := filepath.EvalSymlinks(d.Path)
		if err != nil {
			f.Blocked = d.Dest + " is a dangling symlink"
			return f, nil
		}
		f.Path = target
		if lf, err = m.fs.Inspect(ctx, rt, target, false, true); err != nil {
			return nil, err
		}
	}
	if lf.Dir {
		f.Blocked = d.Dest + " is a directory"
		return f, nil
	}
	f.Exists, f.Mode, f.Owner, f.Group, f.Content = lf.Exists, lf.Mode, lf.Owner, lf.Group, lf.Content
	return f, nil
}

// live is the current value of one resource.
type live struct {
	File *file
	Text string
	Has  bool
	// Exact is set when the desired line is already in the file.
	Exact bool
	Err   error
}

func current(d *Data, f *file) *live {
	lv := &live{File: f}
	if f.Blocked != "" {
		return lv
	}
	switch d.Kind {
	case KindKey, KindUnset:
		doc, err := textedit.Parse(d.Format, f.Content, d.Opts)
		if err != nil {
			lv.Err = fmt.Errorf("%s: %w", d.Dest, err)
			return lv
		}
		lv.Text, lv.Has = doc.Get(d.Key)
	case KindBlock:
		lv.Text, lv.Has = textedit.GetBlock(f.Content, d.Name, d.Opts)
	case KindLine:
		lv.Has = textedit.HasLine(f.Content, d.Text)
		lv.Text, lv.Exact = d.Text, lv.Has
	case KindMatch:
		lv.Text, lv.Has = matchLine(f.Content, d.Match)
		lv.Exact = d.Text != "" && textedit.HasLine(f.Content, d.Text)
		if lv.Exact {
			lv.Text, lv.Has = d.Text, true
		}
	case KindMode:
		lv.Text, lv.Has = fsx.FmtMode(f.Mode), f.Exists
	}
	return lv
}

// matchLine returns the first line that matches re.
func matchLine(data []byte, re string) (string, bool) {
	rx, err := regexp.Compile(re)
	if err != nil {
		return "", false
	}
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSuffix(l, "\r")
		if rx.MatchString(l) {
			return l, true
		}
	}
	return "", false
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	files := map[string]*file{}
	for _, a := range q.Addrs {
		d := m.dataFor(rt, a)
		f := files[d.Path]
		if f == nil {
			var err error
			if f, err = m.read(ctx, rt, d); err != nil {
				return nil, fmt.Errorf("%s: %w", a, err)
			}
			files[d.Path] = f
		}
		lv := current(d, f)
		if lv.Err != nil {
			return nil, lv.Err
		}
		if d.Sensitive && lv.Has && lv.Text != "" && rt.Secrets != nil {
			rt.Secrets.AddSensitive(lv.Text)
		}
		obs.Live[a] = &resource.Live{Exists: lv.Has, Data: lv}
	}
	return obs, nil
}

func liveOf(l *resource.Live) *live {
	if l != nil {
		if lv, ok := l.Data.(*live); ok && lv != nil {
			return lv
		}
	}
	return &live{File: &file{}}
}

func normBody(s string) string { return strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\n") }

// satisfied reports whether the file already holds what d wants.
func satisfied(d *Data, lv *live) bool {
	switch d.Kind {
	case KindKey:
		return lv.Has && textedit.Equal(d.Format, lv.Text, d.Value)
	case KindUnset:
		return !lv.Has
	case KindBlock:
		return lv.Has && normBody(lv.Text) == normBody(d.Text)
	case KindLine, KindMatch:
		return lv.Exact
	case KindMode:
		want, _ := fsx.ParseMode(d.Text)
		return !lv.File.Exists || lv.File.Mode == want
	}
	return false
}

// matchesState reports whether the live value is still what the last apply wrote.
func matchesState(rt *modules.Runtime, st resource.Attrs, lv *live) bool {
	if !lv.Has {
		return st.Bool("absent")
	}
	if st.Bool("absent") {
		return false
	}
	if st.Bool("sensitive") && st.String("hmac") == "" {
		return true
	}
	if h := st.String("hmac"); h != "" {
		if rt.Secrets == nil {
			return true
		}
		got, ok := rt.Secrets.HMAC([]byte(lv.Text))
		return !ok || got == h
	}
	if s := st.String("sha256"); s != "" {
		return fsx.SHA([]byte(normBody(lv.Text))) == s
	}
	return st.String("value") == lv.Text
}

func (m *Mod) show(rt *modules.Runtime, sensitive, has bool, text string) string {
	switch {
	case !has:
		return "(absent)"
	case sensitive && !rt.Opts.ShowSensitive:
		return "(sensitive)"
	}
	text = strings.ReplaceAll(text, "\n", "\\n")
	if len(text) > 60 {
		text = text[:57] + "..."
	}
	return text
}

func (m *Mod) Plan(_ context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	if it.Desired == nil {
		return m.planRemoval(rt, it), nil
	}
	d := it.Desired.Data.(*Data)
	lv := liveOf(it.Live)
	c := &resource.Change{Addr: it.Addr, Desired: it.Desired, Live: it.Live, State: it.State, Sensitive: d.Sensitive}
	if lv.File.Blocked != "" {
		c.Action, c.Label, c.Blocked = resource.Update, verb(d, lv), lv.File.Blocked
		return c, nil
	}
	if satisfied(d, lv) {
		var prev resource.Attrs
		if it.InState {
			prev = it.State
		}
		rec := m.record(rt, d, lv.Text, lv.Has, previousOf(prev, lv), false)
		if !it.InState {
			c.Action, c.Label, c.StateOnly, c.Detail = resource.Adopt, "adopt", true, "already "+m.show(rt, d.Sensitive, lv.Has, lv.Text)
			if d.Kind == KindMode && !lv.File.Exists {
				c.Action, c.Label, c.StateOnly, c.Detail = resource.Noop, "", false, ""
				return c, nil
			}
			c.NewState = rec
			return c, nil
		}
		c.Action = resource.Noop
		if fmt.Sprint(map[string]any(rec)) != fmt.Sprint(map[string]any(it.State)) {
			c.NewState = rec
		}
		return c, nil
	}
	if d.Kind == KindUnset && !lv.File.Exists {
		c.Action = resource.Noop
		return c, nil
	}
	c.Action, c.Label = resource.Update, verb(d, lv)
	if !lv.Has && d.Kind != KindMode {
		c.Action = resource.Create
	}
	if private(d) && lv.Has && len(strings.TrimSpace(lv.Text)) >= 8 && rt.Secrets != nil {
		rt.Secrets.AddSensitive(lv.Text)
	}
	switch d.Kind {
	case KindLine:
		c.Detail = d.Text
	case KindMatch:
		c.Detail = m.show(rt, true, lv.Has, lv.Text) + " -> " + m.show(rt, d.Sensitive, true, d.Text)
	case KindUnset:
		c.Detail = m.show(rt, true, lv.Has, lv.Text) + " -> (absent)"
	default:
		c.Detail = m.show(rt, private(d), lv.Has, lv.Text) + " -> " + m.show(rt, d.Sensitive, true, d.Text)
	}
	if !lv.File.Exists {
		c.Notes = append(c.Notes, "creates "+d.Dest)
	}
	if it.InState && !matchesState(rt, it.State, lv) {
		c.Drift = true
	}
	return c, nil
}

func verb(d *Data, lv *live) string {
	switch d.Kind {
	case KindUnset:
		return "unset"
	case KindBlock:
		if lv.Has {
			return "update block"
		}
		return "add block"
	case KindLine:
		return "add line"
	case KindMatch:
		if lv.Has {
			return "replace line"
		}
		return "add line"
	case KindMode:
		return "chmod"
	}
	return "set"
}

// previous is what a resource held before msw first changed it.
type previous struct {
	exists bool
	text   string
	// hmac replaces text for sensitive values, which live in a backup file instead.
	hmac   string
	backup bool
}

func previousOf(st resource.Attrs, lv *live) previous {
	if st != nil {
		return previous{exists: st.Bool("previous_exists"), text: st.String("previous"), hmac: st.String("previous_hmac"), backup: st.Bool("previous_backup")}
	}
	return previous{exists: lv.Has, text: lv.Text}
}

func (m *Mod) planRemoval(rt *modules.Runtime, it *modules.PlanItem) *resource.Change {
	c := &resource.Change{Addr: it.Addr, Live: it.Live, State: it.State, Sensitive: it.State.Bool("sensitive")}
	lv := liveOf(it.Live)
	forget := func(note string) *resource.Change {
		c.Action, c.Label, c.StateOnly, c.Detail = resource.Forget, "forget", true, note
		return c
	}
	kind := it.State.String("kind")
	switch {
	case lv.File.Blocked != "":
		c.Action, c.Label, c.Blocked = resource.Delete, "restore", lv.File.Blocked
		return c
	case !lv.File.Exists:
		return forget("the file is gone")
	case kind == KindMode:
		return forget("removed from spec; the mode stays")
	case !matchesState(rt, it.State, lv):
		return forget("changed outside msw since the last apply; left as is")
	}
	prev := previousOf(it.State, lv)
	switch {
	case kind == KindLine && prev.exists:
		return forget("the line was there before msw")
	case kind == KindUnset && !prev.exists:
		return forget("it was absent before msw")
	case prev.exists && !prev.backup && prev.hmac == "" && it.State.String("value") == prev.text && !it.State.Bool("absent"):
		return forget("unchanged since msw adopted it")
	case prev.exists && prev.hmac != "" && prev.hmac == it.State.String("hmac"):
		return forget("unchanged since msw adopted it")
	}
	c.Action, c.Label = resource.Delete, "remove"
	if prev.exists {
		c.Label = "restore"
		c.Detail = "back to " + m.show(rt, prev.hmac != "", true, prev.text)
	}
	return c
}
