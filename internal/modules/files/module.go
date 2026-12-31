// Package files manages user and system files: copies, symlinks and templates.
package files

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/resource"
	"msw/internal/spec"
)

const (
	Module = "files"

	ScopeUser   = "user"
	ScopeSystem = "system"

	MethodCopy     = "copy"
	MethodSymlink  = "symlink"
	MethodTemplate = "template"

	// BackupSuffix names the copy of a file that existed before msw took it over.
	BackupSuffix = ".msw-orig"

	labelRestore = "restore"
	// labelResolve marks a conflict the user resolves when the change applies.
	labelResolve = "resolve"
)

type Mod struct {
	modules.Base
	// Out receives diffs shown while resolving a conflict interactively; nil means os.Stdout.
	Out io.Writer

	desired map[resource.Address]*Data
	fs      fsx.Inspector
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankFiles }

func addr(dest string) resource.Address { return resource.Addr(Module, dest) }

func (m *Mod) out() io.Writer {
	if m.Out != nil {
		return m.Out
	}
	return os.Stdout
}

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	m.desired = map[resource.Address]*Data{}
	if rt.Spec == nil {
		return ds, nil
	}
	for _, sc := range []struct {
		name    string
		entries map[string]spec.FileEntry
	}{{ScopeUser, rt.Spec.Files.User}, {ScopeSystem, rt.Spec.Files.System}} {
		keys := make([]string, 0, len(sc.entries))
		for k := range sc.entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			e := sc.entries[k]
			items, err := expand(rt, sc.name, k, e)
			if err != nil {
				return nil, err
			}
			var reqs []resource.Address
			for _, r := range e.Requires {
				a, err := resource.ParseAddress(r)
				if err != nil {
					return nil, fmt.Errorf("files.%s.%s: %w", sc.name, k, err)
				}
				reqs = append(reqs, a)
			}
			for _, d := range items {
				d.Path = fsx.ExpandHome(rt, d.Dest)
				attrs := resource.Attrs{"method": d.Method, "src": d.Key}
				if d.Method != MethodSymlink && e.Mode != "" {
					attrs["mode"] = fsx.FmtMode(d.mode())
				}
				if d.Scope == ScopeSystem {
					attrs["owner"], attrs["group"] = d.owner(), d.group(rt)
				}
				rd := &resource.Desired{
					Addr:      addr(d.Dest),
					Attrs:     attrs,
					Data:      d,
					Requires:  append([]resource.Address(nil), reqs...),
					Pos:       e.Pos,
					Sensitive: e.Sensitive || e.Decrypt == "sops",
				}
				m.desired[rd.Addr] = d
				ds.Resources = append(ds.Resources, rd)
			}
		}
	}
	return ds, nil
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	for _, a := range q.Addrs {
		system, sensitive := false, false
		if d := m.desired[a]; d != nil {
			system = d.Scope == ScopeSystem
			sensitive = m.load(rt, d).sensitive
		} else if st, ok := stateOf(rt, a); ok {
			system = isSystemState(st)
			sensitive = st.Bool("sensitive")
		}
		lf, err := m.fs.Inspect(ctx, rt, fsx.ExpandHome(rt, a.ID), system, true)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a.ID, err)
		}
		obs.Live[a] = liveOf(lf, system, sensitive)
	}
	return obs, nil
}

func stateOf(rt *modules.Runtime, a resource.Address) (resource.Attrs, bool) {
	if rt.State == nil {
		return nil, false
	}
	return rt.State.Get(a)
}

func isSystemState(st resource.Attrs) bool { return st.String("owner") != "" }

func (m *Mod) Plan(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	if it.Desired == nil {
		return m.planRemoval(ctx, rt, it)
	}
	d := it.Desired.Data.(*Data)
	b := m.load(rt, d)
	if b.err != nil {
		return nil, b.err
	}
	if b.sensitive {
		it.Desired.Sensitive = true
	}
	if b.unknown != nil {
		it.Desired.Unknown = true
		if !rt.Opts.SkipSensitive {
			return nil, fmt.Errorf("unknown (cannot decrypt %s: %v); provide the age key or pass --skip-sensitive to skip it", d.Key, b.unknown)
		}
		reason := "unknown (cannot decrypt), skipped"
		return &resource.Change{Addr: it.Addr, Action: resource.Noop, Desired: it.Desired, Live: it.Live, State: it.State, Sensitive: true, Reason: reason, Detail: reason}, nil
	}
	if d.Method != MethodSymlink {
		it.Desired.Attrs["mode"] = fsx.FmtMode(d.mode())
	}
	live := liveData(it.Live)
	if live.Dir {
		return nil, fmt.Errorf("%s is a directory", d.Dest)
	}
	if d.Method == MethodSymlink {
		return m.planLink(ctx, rt, it, d, b, live)
	}
	return m.planFile(ctx, rt, it, d, b, live)
}

func (m *Mod) planFile(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem, d *Data, b *body, live *liveFile) (*resource.Change, error) {
	mode := d.mode()
	owner, group := d.owner(), d.group(rt)
	regular := live.Exists && !live.Link
	contentEq := regular && bytes.Equal(live.Content, b.data)
	modeEq := regular && live.Mode == mode
	ownerEq := d.Scope != ScopeSystem || (live.Owner == owner && live.Group == group)
	var diff []resource.AttrDiff
	var parts []string
	if live.Exists && !contentEq {
		diff = append(diff, contentDiff(b, live))
		parts = append(parts, contentSummary(rt, b, live))
	}
	if regular && !modeEq {
		diff = append(diff, resource.AttrDiff{Name: "mode", Old: fsx.FmtMode(live.Mode), New: fsx.FmtMode(mode)})
		parts = append(parts, "mode "+fsx.FmtMode(live.Mode)+" -> "+fsx.FmtMode(mode))
	}
	if live.Exists && !ownerEq {
		diff = append(diff, resource.AttrDiff{Name: "owner", Old: live.Owner + ":" + live.Group, New: owner + ":" + group})
		parts = append(parts, "owner "+live.Owner+":"+live.Group+" -> "+owner+":"+group)
	}
	c := modules.ThreeWay(it, contentEq && modeEq && ownerEq, diff)
	c.Sensitive = b.sensitive
	if rt.Opts.Diff && !contentEq && c.Action != resource.Noop && c.Action != resource.Adopt {
		c.Preview = strings.TrimRight(unified(rt, d, b, live), "\n")
	}
	switch c.Action {
	case resource.Create:
		c.Detail = describe(rt, d, b)
	case resource.Adopt:
		c.NewState = m.record(rt, d, b, it.State, "")
	case resource.Recreate:
		c.Detail = c.Reason
	case resource.Noop:
		c.NewState = m.record(rt, d, b, it.State, "")
	case resource.Update:
		detail := strings.Join(parts, ", ")
		switch {
		case contentEq:
			c.Label = "chmod"
			if modeEq {
				c.Label = "chown"
			}
			st := it.State
			switch {
			case !it.InState:
				detail += " (adopt)"
			case !modeEq && st.String("mode") == fsx.FmtMode(mode),
				!ownerEq && st.String("owner") == owner && st.String("group") == group:
				c.Drift = true
			}
			c.Detail = detail
		case !it.InState:
			c.Label = "adopt+update"
			bk := d.Dest + BackupSuffix
			c.Detail = "takeover: original saved to " + bk + ", " + detail
			taken, err := m.exists(ctx, rt, d.Path+BackupSuffix, d.Scope == ScopeSystem)
			if err != nil {
				return nil, err
			}
			if taken {
				c.Blocked = bk + " already exists; move it away so msw can back up the current file"
			}
		default:
			liveEdited, srcChanged := changes(rt, it.State, b, live)
			switch {
			case liveEdited && srcChanged:
				return conflict(rt, c, d, detail), nil
			case liveEdited:
				c.Drift = true
				c.Detail = "drift: live file was edited, " + detail
			default:
				c.Detail = detail
			}
		}
	}
	return c, nil
}

func (m *Mod) planLink(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem, d *Data, b *body, live *liveFile) (*resource.Change, error) {
	target := d.linkTarget()
	equal := live.Exists && live.Link && live.Target == target
	var diff []resource.AttrDiff
	if live.Exists && !equal {
		diff = append(diff, resource.AttrDiff{Name: "target", Old: liveDesc(live), New: target})
	}
	c := modules.ThreeWay(it, equal, diff)
	switch c.Action {
	case resource.Create:
		c.Detail = "symlink -> " + target
	case resource.Adopt, resource.Noop:
		c.NewState = m.record(rt, d, b, it.State, "")
	case resource.Recreate:
		c.Detail = c.Reason
	case resource.Update:
		switch {
		case !it.InState:
			c.Label = "adopt+update"
			taken, err := m.exists(ctx, rt, d.Path+BackupSuffix, false)
			if err != nil {
				return nil, err
			}
			switch {
			case !taken:
				c.Detail = "takeover: original saved to " + d.Dest + BackupSuffix + ", symlink -> " + target
			case live.Link:
				c.Detail = "replace symlink (" + liveDesc(live) + "), symlink -> " + target
			default:
				c.Blocked = d.Dest + BackupSuffix + " already exists; move it away so msw can back up the current file"
			}
		case !live.Link && it.State.String("method") != MethodSymlink && !editedSince(rt, it.State, live):
			c.Label, c.Detail = "update", "replace managed file with symlink -> "+target
		case !live.Link:
			return conflict(rt, c, d, "replaced by a regular file"), nil
		default:
			c.Label = "update"
			c.Detail = "relink: " + liveDesc(live) + " -> " + target
			c.Drift = it.State.String("target") != "" && it.State.String("target") != live.Target
		}
	}
	return c, nil
}

func changes(rt *modules.Runtime, st resource.Attrs, b *body, live *liveFile) (liveEdited, srcChanged bool) {
	if st.String("method") == MethodSymlink {
		return !live.Link || live.Target != st.String("target"), true
	}
	notFile := !live.Exists || live.Link
	if !b.sensitive {
		want := st.String("sha256")
		if want == "" {
			return notFile, true
		}
		return notFile || fsx.SHA(live.Content) != want, fsx.SHA(b.data) != want
	}
	if want := st.String("hmac"); want != "" && rt.Secrets != nil {
		if h, ok := rt.Secrets.HMAC(b.data); ok {
			lh, _ := rt.Secrets.HMAC(live.Content)
			return notFile || lh != want, h != want
		}
	}
	// Without the HMAC key live edits cannot be told apart, so live is only compared with desired.
	srcChanged = b.sourceSHA == "" || b.sourceSHA != st.String("source_sha256")
	return !srcChanged, srcChanged
}

// conflict settles a file whose live copy and source both changed: interactive mode asks when the change applies.
func conflict(rt *modules.Runtime, c *resource.Change, d *Data, detail string) *resource.Change {
	c.Conflict = true
	choice := rt.Opts.OnConflict
	if rt.Opts.Interactive {
		choice = labelResolve
	}
	switch choice {
	case labelResolve:
		c.Label = labelResolve
		c.Detail = "conflict: live file and source both changed (" + detail + "); msw asks what to do"
	case "overwrite":
		c.Label = "update"
		c.Detail = "conflict: overwrite local edit, " + detail
	case "keep":
		c.Action, c.Label, c.NewState = resource.Noop, "keep", nil
		c.Detail = "kept local edit"
		c.Reason = "conflict: live file and source both changed"
	default:
		c.Detail = "conflict: live file and source both changed"
		c.Blocked = "conflict: " + d.Dest + " was edited locally and its source changed; use --on-conflict=overwrite or --on-conflict=keep (msw files diff " + d.Dest + " shows the difference)"
	}
	return c
}

// resolve asks how to settle a conflict: overwrite, keep or pull; diff shows the difference and asks again.
func (m *Mod) resolve(rt *modules.Runtime, d *Data, b *body, live *liveFile) (string, error) {
	if rt.Opts.Prompt == nil {
		return "", fmt.Errorf("%s was edited locally and its source changed, and there is no terminal to ask; use --on-conflict", d.Dest)
	}
	if rt.Hold != nil {
		defer rt.Hold()()
	}
	options := []string{"overwrite", "keep", "diff"}
	if live.Exists && !live.Link && pullable(rt, d) == nil {
		options = append(options, "pull")
	}
	for {
		ch, err := rt.Opts.Prompt.Choose(d.Dest+" was edited locally and its source changed", options, "keep")
		if err != nil || ch != "diff" {
			return ch, err
		}
		fmt.Fprintln(m.out(), unified(rt, d, b, live))
	}
}

func (m *Mod) planRemoval(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	c := modules.ThreeWay(it, true, nil)
	st := it.State
	if !it.InState {
		return c, nil
	}
	c.Sensitive = st.Bool("sensitive")
	live := liveData(it.Live)
	system := isSystemState(st)
	if bk := st.String("backup"); bk != "" {
		ok, err := m.exists(ctx, rt, fsx.ExpandHome(rt, bk), system)
		if err != nil {
			return nil, err
		}
		if ok {
			c.Action, c.Label, c.StateOnly = resource.Delete, labelRestore, false
			c.Reason = "removed from spec"
			c.Detail = "restore " + bk
			return c, nil
		}
		c.Notes = append(c.Notes, "backup "+bk+" is missing")
	}
	if c.Action != resource.Delete {
		return c, nil
	}
	forget := func(detail string) {
		c.Action, c.Label, c.StateOnly, c.Detail = resource.Forget, "forget", true, detail
	}
	switch {
	case st.String("method") == MethodSymlink:
		if !live.Link || live.Target != st.String("target") {
			forget("no longer a symlink to " + st.String("target") + "; left in place")
		} else {
			c.Detail = "remove symlink"
		}
	case live.Link || live.Dir:
		forget("no longer a regular file; left in place")
	case editedSince(rt, st, live):
		c.Drift = true
		c.Detail = "removed from spec; the live file was edited since msw wrote it"
	}
	return c, nil
}

func editedSince(rt *modules.Runtime, st resource.Attrs, live *liveFile) bool {
	if want := st.String("sha256"); want != "" {
		return fsx.SHA(live.Content) != want
	}
	if want := st.String("hmac"); want != "" && rt.Secrets != nil {
		if h, ok := rt.Secrets.HMAC(live.Content); ok {
			return h != want
		}
	}
	return false
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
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
		if err := m.remove(ctx, rt, c); err != nil {
			return resource.Result{Addr: c.Addr, Err: err}
		}
		if oc := c.State.String("on_change"); oc != "" {
			rt.AddHandler(modules.Handler{Cmd: oc, Sudo: isSystemState(c.State), Source: c.Addr})
		}
		return modules.Forgotten(c)
	case resource.Create, resource.Recreate, resource.Update:
		d := c.Desired.Data.(*Data)
		b := m.load(rt, d)
		switch {
		case b.err != nil:
			return resource.Result{Addr: c.Addr, Err: b.err}
		case b.unknown != nil:
			return resource.Result{Addr: c.Addr, Err: fmt.Errorf("cannot decrypt %s: %w", d.Key, b.unknown)}
		}
		if c.Label == labelResolve {
			live := liveData(c.Live)
			choice, err := m.resolve(rt, d, b, live)
			switch {
			case err != nil:
				return resource.Result{Addr: c.Addr, Err: err}
			case choice == "keep":
				return resource.Result{Addr: c.Addr, Notes: []string{"kept local edit"}}
			case choice == "pull":
				if !rt.Opts.DryRun {
					if err := pull(d, live.Content); err != nil {
						return resource.Result{Addr: c.Addr, Err: err}
					}
				}
				return modules.OK(c, m.record(rt, d, &body{data: live.Content}, c.State, ""))
			}
		}
		backup, err := m.write(ctx, rt, c, d, b)
		if err != nil {
			r := resource.Result{Addr: c.Addr, Err: err}
			if backup != "" {
				// The original is already in the backup: track it so removal restores it.
				r.State = tracked(rt, d, b.sensitive, c.State, backup)
			}
			return r
		}
		if d.Entry.OnChange != "" {
			rt.AddHandler(modules.Handler{Cmd: d.Entry.OnChange, Sudo: d.Scope == ScopeSystem, Source: c.Addr})
		}
		return modules.OK(c, m.record(rt, d, b, c.State, backup))
	}
	return resource.Result{Addr: c.Addr}
}

// record builds the state entry of a written file; sensitive content is kept only as a source hash and a keyed HMAC.
func (m *Mod) record(rt *modules.Runtime, d *Data, b *body, prev resource.Attrs, backup string) resource.Attrs {
	st := tracked(rt, d, b.sensitive, prev, backup)
	switch {
	case d.Method == MethodSymlink:
		st["target"] = d.linkTarget()
	case b.sensitive:
		if b.sourceSHA != "" {
			st["source_sha256"] = b.sourceSHA
		}
		if rt.Secrets != nil {
			if h, ok := rt.Secrets.HMAC(b.data); ok {
				st["hmac"] = h
			}
		}
	default:
		st["sha256"] = fsx.SHA(b.data)
	}
	return st
}

// tracked is the state entry without the written content: enough to find, restore and remove the file.
func tracked(rt *modules.Runtime, d *Data, sensitive bool, prev resource.Attrs, backup string) resource.Attrs {
	st := resource.Attrs{"method": d.Method, "src": d.Key}
	if d.Method != MethodSymlink {
		st["mode"] = fsx.FmtMode(d.mode())
		if sensitive {
			st["sensitive"] = true
		}
	}
	if d.Scope == ScopeSystem {
		st["owner"], st["group"] = d.owner(), d.group(rt)
	}
	if backup == "" {
		backup = prev.String("backup")
	}
	if backup != "" {
		st["backup"] = backup
	}
	if d.Entry.OnChange != "" {
		st["on_change"] = d.Entry.OnChange
	}
	return st
}

func describe(rt *modules.Runtime, d *Data, b *body) string {
	parts := []string{d.Method, fsx.FmtMode(d.mode())}
	if d.Scope == ScopeSystem {
		parts = append(parts, d.owner()+":"+d.group(rt))
	}
	if b.sensitive {
		parts = append(parts, "(sensitive)")
	}
	return strings.Join(parts, " ")
}

func contentDiff(b *body, live *liveFile) resource.AttrDiff {
	if b.sensitive {
		return resource.AttrDiff{Name: "content", Old: "(sensitive)", New: "(sensitive)", Sensitive: true}
	}
	old := liveDesc(live)
	if live.Exists && !live.Link {
		old = "sha256:" + fsx.SHA(live.Content)[:12]
	}
	return resource.AttrDiff{Name: "content", Old: old, New: "sha256:" + fsx.SHA(b.data)[:12]}
}

func contentSummary(rt *modules.Runtime, b *body, live *liveFile) string {
	if live.Link {
		return "replace " + liveDesc(live)
	}
	if b.sensitive && !rt.Opts.ShowSensitive {
		return "content differs (sensitive)"
	}
	add, del := lineCounts(live.Content, b.data)
	return fmt.Sprintf("content differs (+%d -%d lines)", add, del)
}

func liveDesc(live *liveFile) string {
	switch {
	case !live.Exists:
		return "absent"
	case live.Link:
		return "symlink -> " + live.Target
	case live.Dir:
		return "directory"
	}
	return "regular file"
}
