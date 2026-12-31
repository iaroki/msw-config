package spec

import (
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"msw/internal/ytree"
)

var pkgManagers = []string{"system", "brew", "flatpak"}

// unionLists are list paths merged as a deduplicated union instead of replaced.
var unionLists = [][]string{
	{"packages", "*", "remove"},
	{"packages", "*", "exclude"},
	{"packages", "brew", "taps"},
	{"repos", "copr"},
	{"repos", "enable"},
	{"hooks", "pre_apply"},
	{"hooks", "post_apply"},
	{"settings", "skip"},
	{"update", "managers"},
	{"edits", "*", "lines"},
	{"edits", "*", "unset"},
}

// replaceEntries are map entries a higher-precedence file replaces as a whole instead of merging.
var replaceEntries = [][]string{
	{"secrets", "*"},
	{"scripts", "*"},
	{"downloads", "*"},
	{"git", "*"},
}

// pkgItemKeys tell a full-form item that lacks a name apart from a per-distro map.
var pkgItemKeys = ytree.StructKeys(PkgItem{})

// BlockKeys are the top-level keys a blocks entry may set besides when.
var BlockKeys = []string{"vars", "secrets", "settings", "requires", "system", "repos", "packages", "users", "files", "services", "dconf", "scripts", "downloads", "git", "edits", "update", "hooks"}

// finish interpolates every file before merging, so lists dedupe, files conflict and exclude match on resolved values.
func (l *loader) finish(root *File) (*Spec, error) {
	sources := map[string]Loc{}
	trees := make([]*ytree.Node, len(l.order))
	warnings := l.warn
	for i, f := range l.order {
		trees[i] = f.Tree.Clone()
		w, err := prepare(trees[i], f, l.cond, l.opts.Env, sources)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, w...)
	}
	in, err := newInterp(trees, l.opts)
	if err != nil {
		return nil, err
	}
	merged := ytree.NewMap()
	for i, t := range trees {
		if err := in.expandTree(t); err != nil {
			return nil, err
		}
		l.order[i].Settings = t.Get("settings").Clone()
		warnings = append(warnings, mergeFile(merged, t, l.order[i].IsRoot)...)
	}
	if err := checkFileDests(merged); err != nil {
		return nil, err
	}
	if len(l.opts.Vars) > 0 {
		if !merged.Get("vars").IsMap() {
			merged.Set("vars", ytree.NewMap())
		}
		for _, k := range slices.Sorted(maps.Keys(l.opts.Vars)) {
			setEntry(merged.Get("vars"), k, in.vars[k].Pos, in.vars[k])
		}
	}
	applyExcludes(merged)
	s := &Spec{}
	if err := ytree.Decode(merged, s); err != nil {
		return nil, err
	}
	s.Tree = merged
	s.Cond = l.cond
	s.Root = root
	s.Loaded = l.order
	s.Sources = sources
	s.Warnings = warnings
	s.secrets = in.store
	s.UnknownPaths = unknownPaths(merged)
	for _, name := range slices.Sorted(maps.Keys(in.plaintext)) {
		if in.plaintext[name] {
			s.PlaintextSecrets = append(s.PlaintextSecrets, name)
		}
	}
	for _, scope := range []map[string]FileEntry{s.Files.User, s.Files.System} {
		for k, e := range scope {
			e.Src = sources[k]
			scope[k] = e
		}
	}
	for k, sc := range s.Scripts {
		if sc.RunFile != "" {
			sc.RunSrc = sources[sc.RunFile]
		}
		for _, w := range sc.Watch {
			sc.WatchSrc = append(sc.WatchSrc, sources[w])
		}
		s.Scripts[k] = sc
	}
	return s, nil
}

// prepare filters one file's tree by conditions, merges in its blocks that hold, resolves per-distro names
// and rewrites files sources so they no longer depend on the declaring file.
func prepare(t *ytree.Node, f *File, c Cond, env func(string) (string, bool), sources map[string]Loc) ([]string, error) {
	for _, k := range []string{"kind", "version", "include", "when"} {
		t.Delete(k)
	}
	if !f.IsRoot {
		t.Delete("name")
		t.Delete("description")
	}
	blocks, err := activeBlocks(t, c)
	if err != nil {
		return nil, err
	}
	if err := filterTree(t, f, c, env, sources); err != nil {
		return nil, err
	}
	var warnings []string
	for _, b := range blocks {
		if err := filterTree(b, f, c, env, sources); err != nil {
			return nil, err
		}
		m := &merger{block: true}
		m.mergeMap(t, b, nil)
		warnings = append(warnings, m.warnings...)
	}
	return warnings, nil
}

// activeBlocks removes blocks from a file tree and returns the bodies of those whose when holds, in order.
// Every block is checked, so a mistake shows on machines where it does not apply too.
func activeBlocks(t *ytree.Node, c Cond) ([]*ytree.Node, error) {
	bl := t.Get("blocks")
	t.Delete("blocks")
	if bl.IsNull() {
		return nil, nil
	}
	if !bl.IsSeq() {
		return nil, ytree.Errorf(bl.Pos, "blocks: expected a list")
	}
	var out []*ytree.Node
	for _, b := range bl.Items {
		if !b.IsMap() || b.Entry("when") == nil {
			return nil, ytree.Errorf(b.Pos, "blocks: expected a map with when and the sections it applies to")
		}
		body := ytree.NewMap()
		body.Pos = b.Pos
		for _, e := range b.Entries {
			switch {
			case e.Key == "when":
			case slices.Contains(BlockKeys, e.Key):
				body.Entries = append(body.Entries, e)
			default:
				return nil, ytree.Errorf(e.KeyPos, "blocks: %q is not allowed in a block (allowed: when, %s)", e.Key, strings.Join(BlockKeys, ", "))
			}
		}
		ok, err := EvalWhen(b.Get("when"), c)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, body)
		}
	}
	return out, nil
}

// blockBody drops the blocks.<n> prefix of a key path, so block fields follow the rules of the file body.
func blockBody(p []string) []string {
	if len(p) > 2 && p[0] == "blocks" {
		return p[2:]
	}
	return p
}

// filterTree drops items whose when is false, resolves per-distro names and files sources.
func filterTree(t *ytree.Node, f *File, c Cond, env func(string) (string, bool), sources map[string]Loc) error {
	if pk := t.Get("packages"); pk.IsMap() {
		for _, e := range pk.Entries {
			if !slices.Contains(pkgManagers, e.Key) || !e.Value.IsMap() {
				continue
			}
			if inst := e.Value.Get("install"); inst.IsSeq() {
				items, err := filterItems(inst.Items, c, true)
				if err != nil {
					return err
				}
				inst.Items = items
			}
		}
	}
	if us := t.Get("users"); us.IsSeq() {
		items, err := filterItems(us.Items, c, false)
		if err != nil {
			return err
		}
		us.Items = items
		for _, u := range us.Items {
			if g := u.Get("groups"); g.IsSeq() {
				gi, err := filterItems(g.Items, c, false)
				if err != nil {
					return err
				}
				g.Items = gi
			}
		}
	}
	for _, sec := range [][]string{{"services"}, {"repos", "apt"}, {"repos", "dnf"}, {"repos", "release"}, {"scripts"}, {"downloads"}, {"git"}, {"edits"}} {
		if m := t.Lookup(sec...); m.IsMap() {
			if err := filterMap(m, c); err != nil {
				return err
			}
		}
	}
	if fs := t.Get("files"); fs.IsMap() {
		for _, scope := range fs.Entries {
			if !scope.Value.IsMap() {
				continue
			}
			if err := filterMap(scope.Value, c); err != nil {
				return err
			}
			for _, e := range scope.Value.Entries {
				loc, err := resolveSource(f, e.Key, env)
				if err != nil {
					return ytree.Errorf(e.KeyPos, "%v", err)
				}
				e.Key = loc.Display
				sources[loc.Display] = loc
			}
		}
	}
	if sc := t.Get("scripts"); sc.IsMap() {
		for _, e := range sc.Entries {
			if !e.Value.IsMap() {
				continue
			}
			var refs []*ytree.Node
			if rf := e.Value.Get("run_file"); rf.IsString() {
				refs = append(refs, rf)
			}
			if w := e.Value.Get("watch"); w.IsSeq() {
				refs = append(refs, w.Items...)
			}
			for _, n := range refs {
				if !n.IsString() {
					continue
				}
				loc, err := resolveSource(f, n.Value, env)
				if err != nil {
					return ytree.Errorf(n.Pos, "%v", err)
				}
				n.Value = loc.Display
				sources[loc.Display] = loc
			}
		}
	}
	return nil
}

// filterItems drops items whose when is false and resolves per-distro forms.
func filterItems(items []*ytree.Node, c Cond, pkg bool) ([]*ytree.Node, error) {
	fx := c.Facts
	out := items[:0:0]
	for _, it := range items {
		if it.IsMap() {
			if w := it.Get("when"); w != nil {
				ok, err := EvalWhen(w, c)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				it.Delete("when")
			}
			if pkg && it.Get("name") == nil {
				if len(it.Entries) == 0 || slices.ContainsFunc(it.Keys(), func(k string) bool { return slices.Contains(pkgItemKeys, k) }) {
					return nil, ytree.Errorf(it.Pos, "package item needs a name")
				}
				v, ok := resolvePerDistro(it, fx)
				if !ok {
					continue
				}
				c := v.Clone()
				if c.Pos.IsZero() {
					c.Pos = it.Pos
				}
				out = append(out, c)
				continue
			}
			if name := it.Get("name"); name.IsMap() {
				v, ok := resolvePerDistro(name, fx)
				if !ok {
					continue
				}
				it.Set("name", v.Clone())
			}
		}
		out = append(out, it)
	}
	return out, nil
}

func filterMap(m *ytree.Node, c Cond) error {
	kept := m.Entries[:0:0]
	for _, e := range m.Entries {
		if e.Value.IsMap() {
			if w := e.Value.Get("when"); w != nil {
				ok, err := EvalWhen(w, c)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				e.Value.Delete("when")
			}
		}
		kept = append(kept, e)
	}
	m.Entries = kept
	return nil
}

// resolveSource turns a files source key into a location; its Display is the stable merge key.
// A local source may use $VAR and ${env.VAR}.
func resolveSource(f *File, src string, env func(string) (string, bool)) (Loc, error) {
	var loc Loc
	if f.Loc.Remote != nil {
		if p, err := expandEnv(src, func(string) (string, bool) { return "", true }); err != nil || p != src {
			return Loc{}, fmt.Errorf("%s is remote and cannot use environment variables in the source %q", f.Loc.Display, src)
		}
		rel, err := snapshotRel(&f.Loc, src)
		if err != nil {
			return Loc{}, err
		}
		loc = snapshotLoc(&f.Loc, rel)
	} else {
		p, err := expandEnv(src, env)
		if err != nil {
			return Loc{}, err
		}
		p = filepath.Clean(ExpandHome(p))
		if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(f.Loc.Path), p)
		}
		loc = Loc{Path: p, Display: displayRelativeTo(p, f.Loc.Path, f.Loc.Display)}
	}
	if strings.HasSuffix(src, "/") {
		loc.Display += "/"
	}
	return loc, nil
}

// mergeFile merges a higher-precedence file tree into dst.
func mergeFile(dst, src *ytree.Node, isRoot bool) []string {
	m := &merger{isRoot: isRoot}
	m.mergeMap(dst, src, nil)
	return m.warnings
}

type merger struct {
	isRoot bool
	// block merges a blocks entry into its own file: it overrides the file body without duplicate warnings.
	block    bool
	warnings []string
}

func pathIs(p []string, pattern ...string) bool {
	if len(p) != len(pattern) {
		return false
	}
	for i := range p {
		if pattern[i] != "*" && pattern[i] != p[i] {
			return false
		}
	}
	return true
}

func (m *merger) mergeMap(dst, src *ytree.Node, p []string) {
	for _, e := range src.Entries {
		cp := append(append([]string(nil), p...), e.Key)
		cur := dst.Entry(e.Key)
		if cur == nil || cur.Value.IsNull() {
			if !e.Value.IsMap() && !(e.Value.IsSeq() && pathIs(cp, "packages", "*", "install")) {
				setEntry(dst, e.Key, e.KeyPos, e.Value)
				continue
			}
			// Merge into an empty copy so map and list rules also apply within one file.
			empty := *e.Value
			empty.Entries, empty.Items = nil, nil
			cur = setEntry(dst, e.Key, e.KeyPos, &empty)
		}
		switch {
		case pathIs(cp, "packages", "*", "install") && cur.Value.IsSeq() && e.Value.IsSeq():
			m.mergePkgList(cur.Value, e.Value, cp)
		case matchesAny(cp, unionLists):
			unionScalars(cur.Value, e.Value)
		case pathIs(cp, "users"):
			mergeUsers(cur.Value, e.Value)
		case pathIs(cp, "files", "*") && cur.Value.IsMap() && e.Value.IsMap():
			m.mergeFiles(cur.Value, e.Value)
		case matchesAny(cp, replaceEntries):
			cur.Value, cur.KeyPos = e.Value, e.KeyPos
		case cur.Value.IsMap() && e.Value.IsMap():
			m.mergeMap(cur.Value, e.Value, cp)
		default:
			cur.Value, cur.KeyPos = e.Value, e.KeyPos
		}
	}
}

func setEntry(n *ytree.Node, key string, pos ytree.Pos, v *ytree.Node) *ytree.Entry {
	if e := n.Entry(key); e != nil {
		e.Value, e.KeyPos = v, pos
		return e
	}
	e := &ytree.Entry{Key: key, KeyPos: pos, Value: v}
	n.Entries = append(n.Entries, e)
	return e
}

func unionScalars(dst, src *ytree.Node) {
	if !dst.IsSeq() || !src.IsSeq() {
		*dst = *src
		return
	}
	seen := map[string]bool{}
	for _, it := range dst.Items {
		seen[it.Value] = true
	}
	for _, it := range src.Items {
		if it.IsScalar() && seen[it.Value] {
			continue
		}
		seen[it.Value] = true
		dst.Items = append(dst.Items, it)
	}
}

// itemName returns the resolved name of a package or group item node.
func itemName(n *ytree.Node) string {
	if n.IsScalar() {
		return n.Value
	}
	if nm := n.Get("name"); nm != nil {
		return nm.Value
	}
	return ""
}

func itemVersion(n *ytree.Node) string {
	if v := n.Get("version"); v != nil {
		return v.Value
	}
	return ""
}

func (m *merger) mergePkgList(dst, src *ytree.Node, p []string) {
	idx := map[string]int{}
	for i, it := range dst.Items {
		idx[itemName(it)] = i
	}
	for _, it := range src.Items {
		name := itemName(it)
		if i, ok := idx[name]; ok {
			old := dst.Items[i]
			if m.block {
				dst.Items[i] = it
				continue
			}
			if old.Pos.File == it.Pos.File && old.Pos.Line != it.Pos.Line {
				m.warnings = append(m.warnings, fmt.Sprintf("%s: %q is listed twice in %s (also line %d)", it.Pos, name, ytree.JoinPath(p), old.Pos.Line))
			}
			if ov, nv := itemVersion(old), itemVersion(it); ov != "" && nv != "" && ov != nv {
				m.warnings = append(m.warnings, fmt.Sprintf("%s: %s version %q overrides %q from %s", it.Pos, name, nv, ov, old.Pos))
			}
			// A plain name does not erase details set by a lower-precedence full form.
			if it.IsScalar() && old.IsMap() {
				continue
			}
			dst.Items[i] = it
			continue
		}
		idx[name] = len(dst.Items)
		dst.Items = append(dst.Items, it)
	}
}

func mergeUsers(dst, src *ytree.Node) {
	if !dst.IsSeq() || !src.IsSeq() {
		*dst = *src
		return
	}
	for _, u := range src.Items {
		name := itemName(u)
		var target *ytree.Node
		for _, d := range dst.Items {
			if itemName(d) == name {
				target = d
				break
			}
		}
		if target == nil || !u.IsMap() || !target.IsMap() {
			dst.Items = append(dst.Items, u)
			continue
		}
		for _, e := range u.Entries {
			cur := target.Entry(e.Key)
			switch {
			case cur == nil:
				target.Set(e.Key, e.Value)
			case e.Key == "groups" || e.Key == "remove_groups" || e.Key == "requires":
				mergeNamedList(cur.Value, e.Value)
			default:
				cur.Value = e.Value
			}
		}
	}
}

func mergeNamedList(dst, src *ytree.Node) {
	if !dst.IsSeq() || !src.IsSeq() {
		*dst = *src
		return
	}
	for _, it := range src.Items {
		name := itemName(it)
		replaced := false
		for i, d := range dst.Items {
			if itemName(d) == name {
				dst.Items[i] = it
				replaced = true
				break
			}
		}
		if !replaced {
			dst.Items = append(dst.Items, it)
		}
	}
}

// fileDest returns the destination of a files entry node.
func fileDest(n *ytree.Node) string {
	if n.IsScalar() {
		return n.Value
	}
	if d := n.Get("dest"); d != nil {
		return d.Value
	}
	return ""
}

// mergeFiles merges file entries keyed by source. A spec entry replaces the layers' entries for its dest,
// and a block entry the file body's; checkFileDests reports any other dest that two entries share once every file is merged.
func (m *merger) mergeFiles(dst, src *ytree.Node) {
	for _, e := range src.Entries {
		if dest := fileDest(e.Value); (m.isRoot || m.block) && dest != "" {
			dst.Entries = slices.DeleteFunc(dst.Entries, func(d *ytree.Entry) bool {
				return d.Key != e.Key && (m.block || d.KeyPos.File != e.KeyPos.File) && fileDest(d.Value) == dest
			})
		}
		cur := dst.Entry(e.Key)
		switch {
		case cur == nil:
			dst.Entries = append(dst.Entries, e)
		case cur.Value.IsMap() && e.Value.IsMap():
			m.mergeMap(cur.Value, e.Value, []string{"files", "entry"})
		default:
			cur.Value, cur.KeyPos = e.Value, e.KeyPos
		}
	}
}

func checkFileDests(t *ytree.Node) error {
	files := t.Get("files")
	if !files.IsMap() {
		return nil
	}
	for _, sec := range files.Entries {
		seen := map[string]*ytree.Entry{}
		for _, e := range sec.Value.Entries {
			dest := fileDest(e.Value)
			if d := seen[dest]; d != nil && dest != "" {
				return ytree.Errorf(e.KeyPos, "two sources for %s: %s (%s) and %s (%s); only a spec entry overrides a layer's", dest, d.Key, d.KeyPos, e.Key, e.KeyPos)
			}
			seen[dest] = e
		}
	}
	return nil
}

// applyExcludes drops install items matched by an exclude list.
func applyExcludes(t *ytree.Node) {
	pk := t.Get("packages")
	if !pk.IsMap() {
		return
	}
	for _, e := range pk.Entries {
		ex := e.Value.Get("exclude")
		inst := e.Value.Get("install")
		if !ex.IsSeq() || !inst.IsSeq() {
			continue
		}
		kept := inst.Items[:0:0]
		for _, it := range inst.Items {
			name := itemName(it)
			drop := false
			for _, x := range ex.Items {
				if ok, _ := path.Match(x.Value, name); ok {
					drop = true
					break
				}
			}
			if !drop {
				kept = append(kept, it)
			}
		}
		inst.Items = kept
	}
}

// expandEnv replaces $VAR and ${env.VAR} with environment variables; "$$" is a literal "$".
// Any other ${...} stays as written, since map keys are not interpolated.
func expandEnv(s string, env func(string) (string, bool)) (string, error) {
	if !strings.Contains(s, "$") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		var name string
		switch c := s[i+1]; {
		case c == '$':
			b.WriteByte('$')
			i++
			continue
		case c == '{':
			end := strings.IndexByte(s[i:], '}')
			ref, ok := "", false
			if end >= 0 {
				ref, ok = strings.CutPrefix(strings.TrimSpace(s[i+2:i+end]), "env.")
			}
			if !ok {
				b.WriteByte('$')
				continue
			}
			name = ref
			i += end
		case c == '_' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z':
			j := i + 1
			for j < len(s) && (s[j] == '_' || 'a' <= s[j] && s[j] <= 'z' || 'A' <= s[j] && s[j] <= 'Z' || '0' <= s[j] && s[j] <= '9') {
				j++
			}
			name = s[i+1 : j]
			i = j - 1
		default:
			b.WriteByte('$')
			continue
		}
		if name == "" {
			return "", fmt.Errorf("empty ${env.} in %q", s)
		}
		v, ok := env(name)
		if !ok {
			return "", fmt.Errorf("environment variable %s is not set (source %q)", name, s)
		}
		b.WriteString(v)
	}
	return b.String(), nil
}
