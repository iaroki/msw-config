package dconf

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"msw/internal/gvariant"
	"msw/internal/modules"
	"msw/internal/spec"
	"msw/internal/ytree"
)

// DefaultIgnore lists keys that record window state, history and timestamps rather than settings; * matches any text, / included.
var DefaultIgnore = []string{
	"*/window-state", "*/window-state/*", "*/window-size", "*/window-position", "*/window-maximized", "*/window-width", "*/window-height", "*/window-is-maximized",
	"*/last-*", "*/recent-*", "*/*-history", "*/history", "*/command-history",
	"/org/gtk/settings/file-chooser/*", "/org/gtk/gtk4/settings/file-chooser/*", "/org/gnome/portal/filechooser/*",
	"/org/gnome/shell/app-picker-layout", "/org/gnome/desktop/app-folders/*",
	"/org/gnome/desktop/notifications/application/*", "/org/gnome/desktop/notifications/application-children",
	"/org/gnome/evolution-data-server/*", "/org/gnome/evolution/*",
	"/org/gnome/software/*-timestamp", "/org/gnome/software/check-timestamp",
	"/org/gnome/settings-daemon/plugins/color/night-light-last-coordinates",
	"/org/gnome/shell/welcome-dialog-last-shown-version", "/org/gnome/control-center/last-panel",
	"/org/gnome/epiphany/state/*", "/ca/desrt/dconf-editor/*",
}

// Ignore matches full key paths against glob patterns.
type Ignore []*regexp.Regexp

func NewIgnore(patterns ...[]string) Ignore {
	var out Ignore
	for _, ps := range patterns {
		for _, p := range ps {
			out = append(out, regexp.MustCompile("^"+strings.ReplaceAll(regexp.QuoteMeta(p), `\*`, ".*")+"$"))
		}
	}
	return out
}

func (ig Ignore) Match(path string) bool {
	return slices.ContainsFunc(ig, func(re *regexp.Regexp) bool { return re.MatchString(path) })
}

// ToYAML turns GVariant text from dconf into the spec value that writes it back unchanged.
// Values YAML cannot carry, or that would lose a type, stay {gvariant: "<raw>"}.
func ToYAML(raw, typ string) *ytree.Node {
	raw = strings.TrimSpace(raw)
	if n, err := gvariant.Decode(raw, typ); err == nil && spec.CheckDconfValue(n) == nil {
		if enc, err := gvariant.Encode(n, typ); err == nil && sameAsRaw(enc, raw, typ) {
			return n
		}
	}
	m := ytree.NewMap()
	m.Set("gvariant", ytree.NewString(raw))
	return m
}

func sameAsRaw(enc, raw, typ string) bool {
	if typ != "" {
		return gvariant.EqualAs(enc, raw, typ)
	}
	a, err1 := gvariant.NormalizeAs(enc, "")
	b, err2 := gvariant.NormalizeAs(raw, "")
	return err1 == nil && err2 == nil && a == b
}

// joinDir is the dconf dir of a dump section under the dumped dir.
func joinDir(base, section string) string {
	if section == "/" || section == "" {
		return cleanDir(base)
	}
	return cleanDir(base + "/" + section)
}

func (m *Mod) dumpTree(ctx context.Context, rt *modules.Runtime, dir string) (map[string]map[string]string, error) {
	out, err := m.cmd(ctx, rt, false, "dump", cleanDir(dir)+"/")
	if err != nil {
		return nil, err
	}
	secs, err := gvariant.ParseDump(out.Stdout)
	if err != nil {
		return nil, err
	}
	keys := map[string]map[string]string{}
	for sec, kv := range secs {
		d := joinDir(dir, sec)
		if keys[d] == nil {
			keys[d] = map[string]string{}
		}
		maps.Copy(keys[d], kv)
	}
	return keys, nil
}

func (m *Mod) ignore(rt *modules.Runtime) Ignore {
	var extra []string
	if rt.Config != nil {
		extra = rt.Config.Dconf.Ignore
	}
	return NewIgnore(DefaultIgnore, extra)
}

// layer builds the dconf section of a layer: dir -> key -> value, sorted.
func (m *Mod) layer(rt *modules.Runtime, keys map[string]map[string]string) *ytree.Node {
	sec := ytree.NewMap()
	for _, dir := range slices.Sorted(maps.Keys(keys)) {
		kv := ytree.NewMap()
		for _, key := range slices.Sorted(maps.Keys(keys[dir])) {
			typ, _, _ := m.schemaSet(rt).Lookup(dir, key)
			kv.Set(key, ToYAML(keys[dir][key], typ))
		}
		if len(kv.Entries) > 0 {
			name := dir
			if name == "" {
				name = "/"
			}
			sec.Set(name, kv)
		}
	}
	return sec
}

// Import lists the dconf keys this user set: window state, history and schema defaults are left out.
func (m *Mod) Import(ctx context.Context, rt *modules.Runtime) (*ytree.Node, error) {
	all, err := m.dumpTree(ctx, rt, "")
	if err != nil {
		return nil, err
	}
	ig := m.ignore(rt)
	kept := map[string]map[string]string{}
	var ignored, defaults, n int
	for dir, kv := range all {
		for key, raw := range kv {
			typ, _, _ := m.schemaSet(rt).Lookup(dir, key)
			switch def, ok := m.schemaSet(rt).Default(dir, key); {
			case ig.Match(dir + "/" + key):
				ignored++
				continue
			case ok && sameValue(raw, def, typ):
				defaults++
				continue
			}
			if kept[dir] == nil {
				kept[dir] = map[string]string{}
			}
			kept[dir][key] = raw
			n++
		}
	}
	if ignored+defaults > 0 {
		rt.Notice("dconf: kept %d keys; left out %d that record window state or history (dconf.ignore) and %d equal to their schema default", n, ignored, defaults)
	}
	if n == 0 {
		return nil, nil
	}
	frag := ytree.NewMap()
	frag.Set("dconf", m.layer(rt, kept))
	return frag, nil
}

// RecordOptions configures Record.
type RecordOptions struct {
	// Dir limits the recording to a dconf dir; empty means everything.
	Dir string
	// All keeps keys the ignore list would drop.
	All bool
	// Echo is called for each change dconf watch reports.
	Echo func(path, value string)
	// Watch streams dconf watch output; nil runs the dconf binary.
	Watch func(ctx context.Context, argv, env []string) (io.ReadCloser, func() error, error)
}

// Recording is what changed while recording.
type Recording struct {
	// Set holds changed keys as dconf printed them: dir -> key -> raw.
	Set map[string]map[string]string
	// Reset lists the full paths of keys that went back to their default.
	Reset []string
	// Ignored counts changes the ignore list dropped.
	Ignored int
}

// Layer is the dconf section of the changed keys.
func (m *Mod) Layer(rt *modules.Runtime, r *Recording) *ytree.Node { return m.layer(rt, r.Set) }

func execWatch(ctx context.Context, argv, env []string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(cmd.Environ(), env...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return out, cmd.Wait, nil
}

// Record dumps the dir, watches it until ctx ends or dconf watch exits, dumps again and returns the difference.
func (m *Mod) Record(ctx context.Context, rt *modules.Runtime, o RecordOptions) (*Recording, error) {
	dir := cleanDir(o.Dir)
	before, err := m.dumpTree(ctx, rt, dir)
	if err != nil {
		return nil, err
	}
	watch := o.Watch
	if watch == nil {
		watch = execWatch
	}
	bin := m.bin
	if bin == "" {
		bin = "dconf"
	}
	r, wait, err := watch(ctx, []string{bin, "watch", dir + "/"}, m.env)
	if err != nil {
		return nil, fmt.Errorf("dconf watch: %w", err)
	}
	ParseWatch(r, func(path, value string) {
		if o.Echo != nil {
			o.Echo(path, value)
		}
	})
	_ = r.Close()
	if err := wait(); err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("dconf watch: %w", err)
	}
	after, err := m.dumpTree(context.WithoutCancel(ctx), rt, dir)
	if err != nil {
		return nil, err
	}
	ig := m.ignore(rt)
	rec := &Recording{Set: map[string]map[string]string{}}
	for d, kv := range after {
		for key, raw := range kv {
			if old, ok := before[d][key]; ok && gvariant.Equal(old, raw) && strings.TrimSpace(old) == strings.TrimSpace(raw) {
				continue
			}
			if !o.All && ig.Match(d+"/"+key) {
				rec.Ignored++
				continue
			}
			if rec.Set[d] == nil {
				rec.Set[d] = map[string]string{}
			}
			rec.Set[d][key] = raw
		}
	}
	for d, kv := range before {
		for key := range kv {
			if _, ok := after[d][key]; ok {
				continue
			}
			if !o.All && ig.Match(d+"/"+key) {
				rec.Ignored++
				continue
			}
			rec.Reset = append(rec.Reset, d+"/"+key)
		}
	}
	slices.Sort(rec.Reset)
	return rec, nil
}

// ParseWatch reads dconf watch output: a key path line, then its indented value; an empty value means the key was reset.
func ParseWatch(r io.Reader, fn func(path, value string)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var path string
	var val []string
	flush := func() {
		if path != "" {
			fn(path, strings.Join(val, " "))
		}
		path, val = "", nil
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "/"):
			flush()
			path = strings.TrimSpace(line)
		case strings.TrimSpace(line) == "":
			flush()
		case path != "":
			val = append(val, strings.TrimSpace(line))
		}
	}
	flush()
}
