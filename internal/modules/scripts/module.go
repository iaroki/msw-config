// Package scripts runs user commands once and again when they or the files they watch change.
package scripts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
)

const Module = "scripts"

const (
	guardNone        = ""
	guardSatisfied   = "satisfied"
	guardUnsatisfied = "unsatisfied"
)

// Data is one desired script.
type Data struct {
	Name     string
	Script   spec.Script
	Body     []byte
	Shell    string
	Hash     string
	Dir      string
	Creates  string
	Env      []string
	OnChange bool
}

type Mod struct {
	modules.Base
	// Now stamps runs; defaults to time.Now.
	Now func() time.Time
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankScripts }

func (m *Mod) RunsLast() {}

func (m *Mod) Explicit(d *resource.Desired) bool { return len(d.Requires) > 0 }

func (m *Mod) NeedsPrivilege(_ *modules.Runtime, d *resource.Desired, st resource.Attrs) bool {
	if d != nil {
		return d.Data.(*Data).Script.Sudo
	}
	return st.Bool("undo_sudo")
}

func (m *Mod) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func scopeOf(sudo bool) string {
	if sudo {
		return "system"
	}
	return "user"
}

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil {
		return ds, nil
	}
	for _, name := range slices.Sorted(maps.Keys(rt.Spec.Scripts)) {
		sc := rt.Spec.Scripts[name]
		reqs, err := modules.ParseRequires(sc.Requires)
		if err != nil {
			return nil, fmt.Errorf("scripts.%s: %w", name, err)
		}
		d := &Data{Name: name, Script: sc, Shell: sc.Shell, OnChange: sc.OnChange == nil || *sc.OnChange}
		if d.Shell == "" {
			d.Shell = "sh"
		}
		if sc.Creates != "" {
			d.Creates = fsx.ExpandHome(rt, sc.Creates)
		}
		d.Dir = scriptDir(rt, sc)
		for _, k := range slices.Sorted(maps.Keys(sc.Env)) {
			d.Env = append(d.Env, k+"="+sc.Env[k])
			if slices.Contains(sc.SensitiveEnv, k) && rt.Secrets != nil {
				rt.Secrets.AddSensitive(sc.Env[k])
			}
		}
		ds.Resources = append(ds.Resources, &resource.Desired{
			Addr:      resource.Addr(Module, name),
			Attrs:     resource.Attrs{"scope": scopeOf(sc.Sudo)},
			Data:      d,
			Requires:  reqs,
			Pos:       sc.Pos,
			Sensitive: len(sc.SensitiveEnv) > 0,
			Unknown:   rt.Spec.HasUnknown("scripts", name, "env"),
		})
	}
	return ds, nil
}

func scriptDir(rt *modules.Runtime, sc spec.Script) string {
	if sc.Dir != "" {
		return fsx.ExpandHome(rt, sc.Dir)
	}
	if rt.Spec != nil && rt.Spec.Root != nil && !rt.Spec.Root.Loc.IsRemote() {
		dir := filepath.Dir(rt.Spec.Root.Loc.Path)
		if rt.Origin != nil {
			dir = rt.Origin(dir)
		}
		return dir
	}
	return rt.Facts.Home
}

// load reads the script body and computes the hash of everything that re-runs it.
func (m *Mod) load(ctx context.Context, rt *modules.Runtime, d *Data) error {
	if d.Hash != "" {
		return nil
	}
	sc := d.Script
	d.Body = []byte(sc.Run)
	if sc.RunFile != "" {
		b, err := readLoc(ctx, rt, sc.RunSrc)
		if err != nil {
			return fmt.Errorf("run_file: %w", err)
		}
		d.Body = b
	}
	h := sha256.New()
	fmt.Fprintf(h, "shell=%s\x00sudo=%t\x00", d.Shell, sc.Sudo)
	h.Write(d.Body)
	for _, k := range slices.Sorted(maps.Keys(sc.Env)) {
		v := sc.Env[k]
		if slices.Contains(sc.SensitiveEnv, k) {
			v = "hmac:"
			if rt.Secrets != nil {
				if mac, ok := rt.Secrets.HMAC([]byte(sc.Env[k])); ok {
					v += mac
				}
			}
		}
		fmt.Fprintf(h, "\x00env %s=%s", k, v)
	}
	for _, l := range sc.WatchSrc {
		sum, err := watchSum(ctx, rt, l)
		if err != nil {
			return fmt.Errorf("watch %s: %w", l.Display, err)
		}
		name := l.Display
		if rt.Origin != nil && filepath.IsAbs(name) {
			name = rt.Origin(name)
		}
		fmt.Fprintf(h, "\x00watch %s=%s", name, sum)
	}
	d.Hash = hex.EncodeToString(h.Sum(nil))
	return nil
}

func readLoc(ctx context.Context, rt *modules.Runtime, l spec.Loc) ([]byte, error) {
	if l.IsRemote() && rt.Materialize != nil {
		if err := rt.Materialize(ctx, l); err != nil {
			return nil, err
		}
	}
	return os.ReadFile(l.Path)
}

func watchSum(ctx context.Context, rt *modules.Runtime, l spec.Loc) (string, error) {
	if l.IsRemote() && rt.Materialize != nil {
		if err := rt.Materialize(ctx, l); err != nil {
			return "", err
		}
	}
	fi, err := os.Stat(l.Path)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		b, err := os.ReadFile(l.Path)
		if err != nil {
			return "", err
		}
		return fsx.SHA(b), nil
	}
	h := sha256.New()
	err = filepath.WalkDir(l.Path, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			if e.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(l.Path, p)
		fmt.Fprintf(h, "%s=%s\x00", filepath.ToSlash(rel), fsx.SHA(b))
		return nil
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	for _, a := range q.Addrs {
		var sc spec.Script
		ok := false
		if rt.Spec != nil {
			sc, ok = rt.Spec.Scripts[a.ID]
		}
		if !ok {
			obs.Live[a] = &resource.Live{}
			continue
		}
		g, why, err := m.guard(ctx, rt, sc)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a, err)
		}
		attrs := resource.Attrs{}
		if g != guardNone {
			attrs["guard"] = g
		}
		obs.Live[a] = &resource.Live{Exists: g == guardSatisfied, Attrs: attrs, Data: why}
	}
	return obs, nil
}

// guard checks creates and unless; both must hold for the script to count as done.
func (m *Mod) guard(ctx context.Context, rt *modules.Runtime, sc spec.Script) (string, string, error) {
	if sc.Creates == "" && sc.Unless == "" {
		return guardNone, "", nil
	}
	if sc.Creates != "" {
		ok, err := exists(ctx, rt, fsx.ExpandHome(rt, sc.Creates), sc.Sudo)
		if err != nil {
			return "", "", err
		}
		if !ok {
			return guardUnsatisfied, sc.Creates + " is missing", nil
		}
	}
	if sc.Unless != "" {
		shell := sc.Shell
		if shell == "" {
			shell = "sh"
		}
		_, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{shell, "-c", sc.Unless}, Sudo: sc.Sudo, Dir: scriptDir(rt, sc), KeepLocale: true})
		var ee *runner.ExitError
		switch {
		case errors.As(err, &ee):
			return guardUnsatisfied, "unless failed", nil
		case err != nil:
			return "", "", fmt.Errorf("unless: %w", err)
		}
	}
	if sc.Creates != "" {
		return guardSatisfied, sc.Creates + " exists", nil
	}
	return guardSatisfied, "unless succeeded", nil
}

func exists(ctx context.Context, rt *modules.Runtime, p string, sudo bool) (bool, error) {
	_, err := os.Lstat(p)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case errors.Is(err, fs.ErrPermission) && sudo:
		_, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"test", "-e", p}, Sudo: true})
		var ee *runner.ExitError
		if errors.As(err, &ee) {
			return false, nil
		}
		return err == nil, err
	}
	return false, err
}

func (m *Mod) Plan(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	if it.Desired == nil {
		return planRemoval(it), nil
	}
	d := it.Desired.Data.(*Data)
	if err := m.load(ctx, rt, d); err != nil {
		return nil, err
	}
	g := it.Live.Attrs.String("guard")
	why, _ := it.Live.Data.(string)
	c := &resource.Change{Addr: it.Addr, Desired: it.Desired, Live: it.Live, State: it.State}
	if !it.InState {
		if g == guardSatisfied {
			c.Action, c.Label, c.StateOnly = resource.Adopt, "adopt", true
			c.Detail = "already done (" + why + ")"
			c.NewState = m.record(d, "")
			return c, nil
		}
		c.Action, c.Label, c.Detail = resource.Create, "run", describe(d)
		return c, nil
	}
	changed := it.State.String("hash") != d.Hash
	switch {
	case g == guardUnsatisfied:
		c.Action, c.Label, c.Drift = resource.Update, "re-run", true
		c.Detail = why
	case changed && d.OnChange:
		c.Action, c.Label, c.Detail = resource.Update, "re-run", "script changed"
	default:
		c.Action = resource.Noop
		c.NewState = m.record(d, it.State.String("ran"))
		if changed {
			c.Detail = "changed; onchange is off"
		}
	}
	return c, nil
}

func describe(d *Data) string {
	if d.Script.RunFile != "" {
		return d.Shell + " " + d.Script.RunFile
	}
	line := strings.TrimSpace(d.Script.Run)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i]) + " ..."
	}
	if len(line) > 60 {
		line = line[:57] + "..."
	}
	return line
}

func planRemoval(it *modules.PlanItem) *resource.Change {
	c := &resource.Change{Addr: it.Addr, Live: it.Live, State: it.State}
	if undo := it.State.String("undo"); undo != "" {
		c.Action, c.Label = resource.Delete, "undo"
		c.Detail = describe(&Data{Shell: it.State.String("undo_shell"), Script: spec.Script{Run: undo}})
		return c
	}
	c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
	c.Detail = "removed from spec; no undo"
	return c
}

func (m *Mod) record(d *Data, ran string) resource.Attrs {
	st := resource.Attrs{"hash": d.Hash, "scope": scopeOf(d.Script.Sudo)}
	if ran != "" {
		st["ran"] = ran
	}
	if d.Script.Undo != "" {
		st["undo"] = d.Script.Undo
		st["undo_shell"] = d.Shell
		if d.Script.Sudo {
			st["undo_sudo"] = true
		}
	}
	return st
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].Addr.ID < cs[j].Addr.ID })
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		out = append(out, m.apply(ctx, rt, c))
	}
	return out
}

func (m *Mod) apply(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	switch c.Action {
	case resource.Forget:
		return modules.Forgotten(c)
	case resource.Adopt:
		return modules.OK(c, c.NewState)
	case resource.Delete:
		st := c.State
		err := m.run(ctx, rt, st.String("undo_shell"), []byte(st.String("undo")), st.Bool("undo_sudo"), rt.Facts.Home, false, nil, 0)
		if err != nil {
			return resource.Result{Addr: c.Addr, Err: fmt.Errorf("undo: %w", err), State: st}
		}
		return modules.Forgotten(c)
	case resource.Create, resource.Update:
		d := c.Desired.Data.(*Data)
		if err := m.load(ctx, rt, d); err != nil {
			return resource.Result{Addr: c.Addr, Err: err, State: c.State}
		}
		timeout := time.Duration(d.Script.Timeout) * time.Second
		if err := m.run(ctx, rt, d.Shell, d.Body, d.Script.Sudo, d.Dir, d.Script.Dir != "", d.Env, timeout); err != nil {
			return resource.Result{Addr: c.Addr, Err: err, State: c.State}
		}
		if rt.Opts.DryRun {
			return modules.OK(c, c.State)
		}
		return modules.OK(c, m.record(d, m.now().UTC().Format(time.RFC3339)))
	}
	return resource.Result{Addr: c.Addr}
}

// run writes the body to a private file and runs it, so long scripts never reach argv or ps.
func (m *Mod) run(ctx context.Context, rt *modules.Runtime, shell string, body []byte, sudo bool, dir string, explicit bool, env []string, timeout time.Duration) error {
	if shell == "" {
		shell = "sh"
	}
	if rt.Opts.DryRun {
		_, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{shell, "<script>"}, Sudo: sudo, Mutates: true})
		return err
	}
	tmp, err := os.MkdirTemp("", "msw-script-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck
	f := filepath.Join(tmp, "script")
	if err := os.WriteFile(f, body, 0o700); err != nil {
		return err
	}
	argv := []string{shell, f}
	if _, err := os.Stat(dir); err != nil {
		switch {
		case explicit && sudo && errors.Is(err, fs.ErrPermission):
			// The directory is only reachable as root, so change into it inside the privileged shell.
			argv, dir = []string{shell, "-c", `cd "$1" && exec "$0" "$2"`, shell, dir, f}, ""
		case explicit:
			return fmt.Errorf("dir %s: %w", dir, err)
		default:
			dir = ""
		}
	}
	_, err = rt.Cmd(ctx, runner.Cmd{Argv: argv, Sudo: sudo, Dir: dir, Env: env, Mutates: true, Stream: true, Timeout: timeout, KeepLocale: true})
	return err
}
