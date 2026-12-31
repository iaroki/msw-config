// Package git manages git clones: pinned to a tag or commit, or following a branch that msw update fast-forwards.
package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"msw/internal/graph"
	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
)

const Module = "git"

// Ref kinds.
const (
	KindTag     = "tag"
	KindCommit  = "commit"
	KindBranch  = "branch"
	KindDefault = "default"
)

// Data is one desired clone.
type Data struct {
	Dest string
	Path string
	Repo spec.GitRepo
}

// live is what a destination holds.
type live struct {
	Exists bool
	IsRepo bool
	Head   string
	Origin string
	Branch string
	Dirty  bool
}

type remoteRef struct {
	kind   string
	commit string
}

type Mod struct {
	modules.Base

	refs map[string]remoteRef
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankGit }

func addr(dest string) resource.Address { return resource.Addr(Module, dest) }

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil {
		return ds, nil
	}
	for _, dest := range slices.Sorted(maps.Keys(rt.Spec.Git)) {
		g := rt.Spec.Git[dest]
		reqs, err := modules.ParseRequires(g.Requires)
		if err != nil {
			return nil, fmt.Errorf("git.%s: %w", dest, err)
		}
		clean := fsx.CleanDest(dest)
		attrs := resource.Attrs{"repo": g.Repo}
		if g.Ref != "" {
			attrs["ref"] = g.Ref
		}
		ds.Resources = append(ds.Resources, &resource.Desired{
			Addr:     addr(clean),
			Attrs:    attrs,
			Data:     &Data{Dest: clean, Path: fsx.ExpandHome(rt, clean), Repo: g},
			Requires: reqs,
			Pos:      g.Pos,
		})
	}
	return ds, nil
}

func (m *Mod) Edges(_ *modules.Runtime, inv *modules.Inventory) []graph.Edge {
	var edges []graph.Edge
	for _, pkg := range []resource.Address{resource.Addr("packages.system", "git"), resource.Addr("packages.brew", "git")} {
		if inv.Desired[pkg] == nil {
			continue
		}
		for a := range inv.Desired {
			if a.Module == Module {
				edges = append(edges, graph.Edge{From: a, To: pkg, Kind: graph.Hard, Reason: "inferred: git"})
			}
		}
	}
	return edges
}

func bin(rt *modules.Runtime) string {
	if rt.Binary != nil {
		if b, err := rt.Binary("git"); err == nil && b != "" {
			return b
		}
	}
	return "git"
}

var gitEnv = []string{"GIT_TERMINAL_PROMPT=0"}

func (m *Mod) git(ctx context.Context, rt *modules.Runtime, dir string, mutates bool, args ...string) (string, error) {
	argv := append([]string{bin(rt)}, args...)
	if dir != "" {
		argv = append([]string{bin(rt), "-C", dir}, args...)
	}
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: argv, Env: gitEnv, Mutates: mutates})
	return strings.TrimSpace(string(out.Stdout)), err
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	for _, a := range q.Addrs {
		lv, err := m.inspect(ctx, rt, fsx.ExpandHome(rt, a.ID))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a, err)
		}
		l := &resource.Live{Exists: lv.Exists, Data: lv}
		if lv.IsRepo {
			l.Attrs = resource.Attrs{"commit": lv.Head, "version": short(lv.Head)}
		}
		obs.Live[a] = l
	}
	return obs, nil
}

func short(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}

func (m *Mod) inspect(ctx context.Context, rt *modules.Runtime, p string) (*live, error) {
	fi, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return &live{}, nil
	}
	if err != nil {
		return nil, err
	}
	lv := &live{Exists: true}
	if !fi.IsDir() {
		return lv, nil
	}
	if _, err := os.Stat(filepath.Join(p, ".git")); err != nil {
		return lv, nil
	}
	top, err := m.git(ctx, rt, p, false, "rev-parse", "--show-toplevel")
	if err != nil {
		return lv, nil
	}
	if same, _ := sameDir(top, p); !same {
		return lv, nil
	}
	lv.IsRepo = true
	lv.Head, _ = m.git(ctx, rt, p, false, "rev-parse", "HEAD")
	lv.Origin, _ = m.git(ctx, rt, p, false, "remote", "get-url", "origin")
	lv.Branch, _ = m.git(ctx, rt, p, false, "symbolic-ref", "-q", "--short", "HEAD")
	st, err := m.git(ctx, rt, p, false, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	lv.Dirty = st != ""
	return lv, nil
}

func sameDir(a, b string) (bool, error) {
	ai, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(ai, bi), nil
}

// NormalizeURL makes clone URLs comparable: scheme, user, port, .git suffix and case of the host do not matter.
func NormalizeURL(u string) string {
	u = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(u), "/"), ".git")
	scheme := false
	for _, p := range []string{"https://", "http://", "ssh://", "git://", "file://"} {
		if rest, ok := strings.CutPrefix(u, p); ok {
			u, scheme = rest, true
			break
		}
	}
	if at := strings.IndexByte(u, '@'); at >= 0 && !strings.ContainsAny(u[:at], "/:") {
		u = u[at+1:]
	}
	host, path, _ := strings.Cut(u, "/")
	switch h, rest, ok := strings.Cut(host, ":"); {
	case ok && scheme:
		host = h
	case ok:
		host, path = h, strings.TrimPrefix(rest+"/"+path, "/")
		path = strings.TrimSuffix(path, "/")
	}
	return strings.ToLower(host) + "/" + path
}

// resolve finds the kind and commit of a ref on the remote, once per run.
func (m *Mod) resolve(ctx context.Context, rt *modules.Runtime, repo, ref string) (remoteRef, error) {
	switch {
	case ref == "":
		return remoteRef{kind: KindDefault}, nil
	case spec.IsCommitRef(ref):
		return remoteRef{kind: KindCommit, commit: ref}, nil
	}
	key := repo + "\x00" + ref
	if r, ok := m.refs[key]; ok {
		return r, nil
	}
	if rt.Opts.Offline {
		return remoteRef{}, fmt.Errorf("cannot resolve %s of %s offline", ref, repo)
	}
	out, err := m.git(ctx, rt, "", false, "ls-remote", "--tags", "--heads", "--", repo, ref, "refs/tags/"+ref+"^{}")
	if err != nil {
		return remoteRef{}, err
	}
	var r remoteRef
	for _, line := range strings.Split(out, "\n") {
		sha, name, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		switch name {
		case "refs/tags/" + ref + "^{}":
			r = remoteRef{kind: KindTag, commit: sha}
		case "refs/tags/" + ref:
			if r.kind != KindTag {
				r = remoteRef{kind: KindTag, commit: sha}
			}
		case "refs/heads/" + ref:
			if r.kind == "" {
				r = remoteRef{kind: KindBranch, commit: sha}
			}
		}
	}
	if r.kind == "" {
		return remoteRef{}, fmt.Errorf("%s has no branch or tag %q", repo, ref)
	}
	if m.refs == nil {
		m.refs = map[string]remoteRef{}
	}
	m.refs[key] = r
	return r, nil
}

func liveOf(l *resource.Live) *live {
	if l != nil {
		if lv, ok := l.Data.(*live); ok && lv != nil {
			return lv
		}
	}
	return &live{}
}

// target is what a plan converges to: a commit for pinned refs, the branch for floating ones.
type target struct {
	kind     string
	commit   string
	rollback bool
}

func pinned(kind string) bool { return kind == KindTag || kind == KindCommit }

func (m *Mod) Plan(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	if it.Desired == nil {
		return m.planRemoval(ctx, rt, it)
	}
	d := it.Desired.Data.(*Data)
	g := d.Repo
	lv := liveOf(it.Live)
	c := &resource.Change{Addr: it.Addr, Desired: it.Desired, Live: it.Live, State: it.State}
	refDesc := g.Repo
	if g.Ref != "" {
		refDesc += "@" + g.Ref
	}
	if !lv.Exists {
		if _, err := m.resolve(ctx, rt, g.Repo, g.Ref); err != nil {
			return nil, err
		}
		c.Action, c.Label, c.Detail = resource.Create, "clone", refDesc
		return c, nil
	}
	if !lv.IsRepo {
		c.Action, c.Label = resource.Update, "clone"
		c.Blocked = d.Dest + " exists and is not a git repository; move it away"
		return c, nil
	}
	if NormalizeURL(lv.Origin) != NormalizeURL(g.Repo) {
		c.Action, c.Label = resource.Update, "clone"
		c.Blocked = fmt.Sprintf("%s is a clone of %s, not %s", d.Dest, lv.Origin, g.Repo)
		return c, nil
	}
	t, err := m.target(ctx, rt, it, g, lv)
	if err != nil {
		return nil, err
	}
	record := func(commit string) resource.Attrs {
		return recordOf(g, t.kind, commit, it.InState && it.State.Bool("created"))
	}
	needCheckout := ""
	switch {
	case pinned(t.kind) || t.rollback:
		if lv.Head != t.commit {
			needCheckout = "checkout " + short(t.commit)
			if g.Ref != "" && !t.rollback {
				needCheckout = "checkout " + g.Ref
			}
		}
	case t.kind == KindBranch && lv.Branch != g.Ref:
		needCheckout = "switch to " + g.Ref
	}
	if needCheckout == "" {
		if !it.InState {
			c.Action, c.Label, c.Detail, c.StateOnly = resource.Adopt, "adopt", "already "+refDesc, true
			c.NewState = record(lv.Head)
			return c, nil
		}
		c.Action = resource.Noop
		c.NewState = record(lv.Head)
		return c, nil
	}
	c.Action, c.Label, c.Detail = resource.Update, needCheckout, short(lv.Head)+" -> "+short(t.commit)
	if t.kind == KindBranch && !t.rollback {
		c.Detail = lv.Branch + " -> " + g.Ref
	}
	if !it.InState {
		c.Label = "adopt+" + needCheckout
	} else if pinned(t.kind) && it.State.String("ref") == g.Ref && it.State.String("commit") != lv.Head {
		c.Drift = true
	}
	if lv.Dirty {
		c.Blocked = d.Dest + " has local changes; commit, stash or discard them first"
	} else if t.rollback {
		if ok, why, err := m.safe(ctx, rt, d.Path); err != nil {
			return nil, err
		} else if !ok {
			c.Blocked = d.Dest + ": " + why
		}
	}
	return c, nil
}

func (m *Mod) target(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem, g spec.GitRepo, lv *live) (target, error) {
	if rt.Generation != nil {
		if gs, ok := rt.Generation[it.Addr]; ok && gs.String("repo") == g.Repo && gs.String("ref") == g.Ref {
			if k := gs.String("kind"); (k == KindBranch || k == KindDefault) && gs.String("commit") != "" {
				return target{kind: k, commit: gs.String("commit"), rollback: true}, nil
			}
		}
	}
	if g.Ref == "" {
		return target{kind: KindDefault}, nil
	}
	if spec.IsCommitRef(g.Ref) {
		return target{kind: KindCommit, commit: g.Ref}, nil
	}
	// An unchanged tag whose HEAD still matches state needs no network.
	if it.InState && it.State.String("ref") == g.Ref && it.State.String("repo") == g.Repo {
		k := it.State.String("kind")
		if k == KindTag && it.State.String("commit") == lv.Head {
			return target{kind: k, commit: lv.Head}, nil
		}
		if k == KindBranch {
			return target{kind: k}, nil
		}
	}
	r, err := m.resolve(ctx, rt, g.Repo, g.Ref)
	if err != nil {
		return target{}, err
	}
	if r.kind == KindBranch {
		return target{kind: KindBranch}, nil
	}
	return target{kind: r.kind, commit: r.commit}, nil
}

func recordOf(g spec.GitRepo, kind, commit string, created bool) resource.Attrs {
	st := resource.Attrs{"repo": g.Repo, "kind": kind, "commit": commit}
	if g.Ref != "" {
		st["ref"] = g.Ref
	}
	if created {
		st["created"] = true
	}
	return st
}

// safe reports whether deleting or moving a clone loses nothing: no changes, stash or commits missing from a remote.
func (m *Mod) safe(ctx context.Context, rt *modules.Runtime, p string) (bool, string, error) {
	st, err := m.git(ctx, rt, p, false, "-c", "status.showUntrackedFiles=all", "status", "--porcelain")
	if err != nil {
		return false, "", err
	}
	if st != "" {
		return false, "has local changes", nil
	}
	// Ignored files can be secrets (.env) or work that is costly to rebuild, so they also keep the clone.
	if ig, err := m.git(ctx, rt, p, false, "status", "--porcelain", "--ignored=matching", "--untracked-files=all"); err != nil {
		return false, "", err
	} else if ig != "" {
		return false, "has ignored files", nil
	}
	if wt, err := m.git(ctx, rt, p, false, "worktree", "list", "--porcelain"); err != nil {
		return false, "", err
	} else if strings.Count(wt, "worktree ") > 1 {
		return false, "has linked worktrees", nil
	}
	if s, err := m.git(ctx, rt, p, false, "stash", "list"); err != nil {
		return false, "", err
	} else if s != "" {
		return false, "has stashed changes", nil
	}
	if s, err := m.git(ctx, rt, p, false, "log", "HEAD", "--branches", "--not", "--remotes", "-1", "--format=%H"); err != nil {
		return false, "", err
	} else if s != "" {
		return false, "has commits that are on no remote", nil
	}
	return true, "", nil
}

func (m *Mod) planRemoval(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	c := &resource.Change{Addr: it.Addr, Live: it.Live, State: it.State}
	lv := liveOf(it.Live)
	forget := func(note string) *resource.Change {
		c.Action, c.Label, c.StateOnly, c.Detail = resource.Forget, "forget", true, note
		return c
	}
	switch {
	case !lv.Exists:
		return forget("already gone"), nil
	case !it.State.Bool("created"):
		return forget("removed from spec; msw did not clone it, so it stays"), nil
	case !lv.IsRepo || NormalizeURL(lv.Origin) != NormalizeURL(it.State.String("repo")):
		return forget("removed from spec; it is no longer msw's clone, so it stays"), nil
	}
	ok, why, err := m.safe(ctx, rt, fsx.ExpandHome(rt, it.Addr.ID))
	if err != nil {
		return nil, err
	}
	if !ok {
		return forget("removed from spec; kept because it " + why), nil
	}
	c.Action, c.Label, c.Detail = resource.Delete, "delete", "clone of "+it.State.String("repo")
	return c, nil
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		out = append(out, m.apply(ctx, rt, c))
	}
	return out
}

func (m *Mod) apply(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	fail := func(err error) resource.Result { return resource.Result{Addr: c.Addr, Err: err, State: c.State} }
	switch c.Action {
	case resource.Forget:
		return modules.Forgotten(c)
	case resource.Adopt:
		return modules.OK(c, c.NewState)
	case resource.Delete:
		p := fsx.ExpandHome(rt, c.Addr.ID)
		if rt.Opts.DryRun {
			return modules.Forgotten(c)
		}
		ok, why, err := m.safe(ctx, rt, p)
		if err != nil {
			return fail(err)
		}
		if !ok {
			return fail(fmt.Errorf("%s %s; left in place", c.Addr.ID, why))
		}
		if err := os.RemoveAll(p); err != nil {
			return fail(err)
		}
		return modules.Forgotten(c)
	case resource.Create:
		d := c.Desired.Data.(*Data)
		r, err := m.resolve(ctx, rt, d.Repo.Repo, d.Repo.Ref)
		if err != nil {
			return fail(err)
		}
		if err := m.clone(ctx, rt, d, r); err != nil {
			return fail(err)
		}
		return m.done(ctx, rt, c, d, r.kind, true)
	case resource.Update:
		d := c.Desired.Data.(*Data)
		t, err := m.target(ctx, rt, &modules.PlanItem{Addr: c.Addr, State: c.State, InState: c.State != nil, Live: c.Live}, d.Repo, liveOf(c.Live))
		if err != nil {
			return fail(err)
		}
		if err := m.checkout(ctx, rt, d, t); err != nil {
			return fail(err)
		}
		return m.done(ctx, rt, c, d, t.kind, c.State.Bool("created"))
	}
	return resource.Result{Addr: c.Addr}
}

func (m *Mod) done(ctx context.Context, rt *modules.Runtime, c *resource.Change, d *Data, kind string, created bool) resource.Result {
	if rt.Opts.DryRun {
		return modules.OK(c, c.State)
	}
	head, err := m.git(ctx, rt, d.Path, false, "rev-parse", "HEAD")
	if err != nil {
		return resource.Result{Addr: c.Addr, Err: err, State: c.State}
	}
	return modules.OK(c, recordOf(d.Repo, kind, head, created))
}

func (m *Mod) clone(ctx context.Context, rt *modules.Runtime, d *Data, r remoteRef) error {
	g := d.Repo
	if !rt.Opts.DryRun {
		if err := os.MkdirAll(filepath.Dir(d.Path), 0o755); err != nil {
			return err
		}
	}
	args := []string{"clone"}
	if r.kind != KindCommit {
		if g.Depth > 0 {
			args = append(args, "--depth", fmt.Sprint(g.Depth))
		}
		if g.Ref != "" {
			args = append(args, "--branch", g.Ref)
		}
	}
	if g.Submodules {
		args = append(args, "--recurse-submodules")
	}
	args = append(args, "--", g.Repo, d.Path)
	if _, err := m.git(ctx, rt, "", true, args...); err != nil {
		return err
	}
	if r.kind == KindCommit {
		if _, err := m.git(ctx, rt, d.Path, true, "checkout", "--detach", r.commit); err != nil {
			return err
		}
		if g.Submodules {
			_, err := m.git(ctx, rt, d.Path, true, "submodule", "update", "--init", "--recursive")
			return err
		}
	}
	return nil
}

func (m *Mod) checkout(ctx context.Context, rt *modules.Runtime, d *Data, t target) error {
	g := d.Repo
	fetch := func(ref string) error {
		args := []string{"fetch"}
		if g.Depth > 0 && t.kind != KindCommit {
			args = append(args, "--depth", fmt.Sprint(g.Depth))
		}
		args = append(args, "origin", ref)
		_, err := m.git(ctx, rt, d.Path, true, args...)
		return err
	}
	switch {
	case t.rollback:
		branch := ""
		if t.kind == KindBranch {
			branch = g.Ref
		}
		if err := m.ensureCommit(ctx, rt, d, t.commit, fetch); err != nil {
			return err
		}
		if branch == "" {
			// A default-branch entry moves the default branch only; any other checked-out branch is left as it is.
			cur, err1 := m.git(ctx, rt, d.Path, false, "symbolic-ref", "-q", "--short", "HEAD")
			def, err2 := m.git(ctx, rt, d.Path, false, "symbolic-ref", "-q", "--short", "refs/remotes/origin/HEAD")
			if err1 == nil && err2 == nil && "origin/"+cur == def {
				branch = cur
			}
		}
		args := []string{"checkout", "--detach", t.commit}
		if branch != "" {
			args = []string{"checkout", "-B", branch, t.commit}
		}
		if _, err := m.git(ctx, rt, d.Path, true, args...); err != nil {
			return err
		}
	case t.kind == KindBranch:
		if err := m.trackBranch(ctx, rt, d.Path, g.Ref); err != nil {
			return err
		}
		if err := fetch(g.Ref + ":refs/remotes/origin/" + g.Ref); err != nil {
			return err
		}
		if !rt.Opts.DryRun {
			if _, err := m.git(ctx, rt, d.Path, false, "rev-parse", "--verify", "-q", "refs/heads/"+g.Ref); err == nil {
				if _, err := m.git(ctx, rt, d.Path, false, "merge-base", "--is-ancestor", "refs/heads/"+g.Ref, "refs/remotes/origin/"+g.Ref); err != nil {
					return fmt.Errorf("local branch %s has commits that are not on origin/%s; push or move them first", g.Ref, g.Ref)
				}
			}
		}
		if _, err := m.git(ctx, rt, d.Path, true, "checkout", "-B", g.Ref, "origin/"+g.Ref); err != nil {
			return err
		}
		if _, err := m.git(ctx, rt, d.Path, true, "branch", "--set-upstream-to=origin/"+g.Ref, g.Ref); err != nil {
			return err
		}
	default:
		ref := g.Ref
		if t.kind == KindTag {
			ref = "refs/tags/" + g.Ref + ":refs/tags/" + g.Ref
		}
		if err := m.ensureCommit(ctx, rt, d, t.commit, func(string) error { return fetch(ref) }); err != nil {
			return err
		}
		if _, err := m.git(ctx, rt, d.Path, true, "checkout", "--detach", t.commit); err != nil {
			return err
		}
	}
	if g.Submodules {
		_, err := m.git(ctx, rt, d.Path, true, "submodule", "update", "--init", "--recursive")
		return err
	}
	return nil
}

// trackBranch adds branch to the fetch refspecs of a single-branch clone (--depth or --branch implies one),
// so the branch can track origin and pull --ff-only works.
func (m *Mod) trackBranch(ctx context.Context, rt *modules.Runtime, p, branch string) error {
	out, err := m.git(ctx, rt, p, false, "config", "--get-all", "remote.origin.fetch")
	if err != nil && out != "" {
		return err
	}
	for _, spec := range strings.Split(out, "\n") {
		spec = strings.TrimPrefix(strings.TrimSpace(spec), "+")
		if strings.HasPrefix(spec, "refs/heads/*:") || strings.HasPrefix(spec, "refs/heads/"+branch+":") {
			return nil
		}
	}
	_, err = m.git(ctx, rt, p, true, "remote", "set-branches", "--add", "origin", branch)
	return err
}

// ensureCommit fetches until commit is present; servers that refuse fetching by id get a full fetch.
func (m *Mod) ensureCommit(ctx context.Context, rt *modules.Runtime, d *Data, commit string, fetch func(string) error) error {
	if rt.Opts.DryRun {
		return nil
	}
	has := func() bool {
		_, err := m.git(ctx, rt, d.Path, false, "cat-file", "-e", commit+"^{commit}")
		return err == nil
	}
	if has() {
		return nil
	}
	if err := fetch(commit); err == nil && has() {
		return nil
	}
	args := []string{"fetch", "--tags", "origin"}
	if _, err := os.Stat(filepath.Join(d.Path, ".git", "shallow")); err == nil {
		args = []string{"fetch", "--unshallow", "--tags", "origin"}
	}
	if _, err := m.git(ctx, rt, d.Path, true, args...); err != nil {
		return err
	}
	if !has() {
		return fmt.Errorf("commit %s is not on %s", commit, d.Repo.Repo)
	}
	return nil
}

// Upgrade fast-forwards clones that follow a branch and records their new commits.
func (m *Mod) Upgrade(ctx context.Context, rt *modules.Runtime, names []string) error {
	var errs []error
	for _, a := range rt.State.Addresses() {
		if a.Module != Module || len(names) > 0 && !slices.Contains(names, a.ID) {
			continue
		}
		st, _ := rt.State.Get(a)
		if k := st.String("kind"); k != KindBranch && k != KindDefault {
			continue
		}
		p := fsx.ExpandHome(rt, a.ID)
		lv, err := m.inspect(ctx, rt, p)
		if err != nil || !lv.IsRepo {
			continue
		}
		if lv.Branch == "" {
			errs = append(errs, fmt.Errorf("%s: detached HEAD; run msw apply to put it back on its branch", a.ID))
			continue
		}
		if _, err := m.git(ctx, rt, p, true, "pull", "--ff-only"); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.ID, err))
			continue
		}
		if rt.Opts.DryRun {
			continue
		}
		head, err := m.git(ctx, rt, p, false, "rev-parse", "HEAD")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		nst := st.Clone()
		nst["commit"] = head
		rt.State.Set(a, nst)
	}
	return errors.Join(errs...)
}
