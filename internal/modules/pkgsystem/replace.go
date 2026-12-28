package pkgsystem

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
)

// itemOf is the spec item of a change.
func itemOf(c *resource.Change) spec.PkgItem {
	if c.Desired == nil {
		return spec.PkgItem{}
	}
	return c.Desired.Data.(*Data).Item
}

// txOpts are the transaction options of an item; replaces adds --allowerasing.
func txOpts(item spec.PkgItem) TxOpts {
	return TxOpts{AllowErasing: len(item.Replaces) > 0, WeakDeps: item.WeakDeps, Exclude: item.ExcludePackages}
}

func isGlob(p string) bool { return strings.ContainsAny(p, "*?[") }

// installedOlds lists the plain (non-glob) replaces entries installed under that exact name, in spec order;
// the first is the one dnf swap takes out. Globs only permit removals.
func installedOlds(item spec.PkgItem, inst map[string]Pkg) []string {
	var out []string
	for _, r := range item.Replaces {
		if _, ok := inst[r]; ok && !isGlob(r) && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// permitted reports whether the item's replaces list lets a transaction remove name.
func permitted(item spec.PkgItem, name string) bool {
	for _, r := range item.Replaces {
		if ok, _ := path.Match(r, name); ok {
			return true
		}
	}
	return false
}

// exactNames are the install items matched by exact package name only: provider matching could take
// one variant for another (intel-media-driver provides libva-intel-media-driver).
func exactNames(rt *modules.Runtime) map[string]bool {
	out := map[string]bool{}
	for _, it := range section(rt).Install {
		if len(it.Replaces) > 0 {
			out[it.Name] = true
		}
	}
	return out
}

// restoreOf is the package a reverse swap brings back for a dropped item that replaced packages.
func restoreOf(c *resource.Change) string {
	first, _, _ := strings.Cut(c.State.String("replaced"), ",")
	return strings.TrimSpace(first)
}

// isSwapBack reports a dropped item that replaced packages: removing it swaps the first of them back in.
func isSwapBack(c *resource.Change) bool {
	return c.Action == resource.Delete && c.Desired == nil && restoreOf(c) != ""
}

// isReplace reports a desired change with replaces that runs a transaction: the target is missing, or an old
// package it replaces is still installed.
func (m *Mod) isReplace(c *resource.Change, inst map[string]Pkg) bool {
	item := itemOf(c)
	if len(item.Replaces) == 0 || c.Action == resource.Forget {
		return false
	}
	return needsInstall(c) || len(installedOlds(item, inst)) > 0
}

func joinDetail(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ", ")
}

// planReplace turns the change of an item with replaces into one swap when an old package is installed.
func (m *Mod) planReplace(it *modules.PlanItem, c *resource.Change) {
	item := it.Desired.Data.(*Data).Item
	olds := installedOlds(item, m.installed)
	if len(olds) == 0 {
		return
	}
	_, live := livePkg(c)
	c.Detail = joinDetail("replaces "+strings.Join(olds, ", "), pinDetail(item, ""))
	c.StateOnly, c.Drift = false, false
	if !live {
		c.Action, c.Label = resource.Update, "swap"
		if it.InState {
			c.Reason = strings.Join(olds, ", ") + " is back"
		}
		return
	}
	c.Action, c.Label = resource.Update, "replace"
	c.Detail = "remove " + strings.Join(olds, ", ") + " (replaced by " + item.Name + ")"
}

// replaceCheck is the simulated outcome of a replacement.
type replaceCheck struct {
	// missing names the package that nothing in the enabled repos provides.
	missing    string
	removed    []string
	collateral []Pkg
	blocked    string
}

// checkReplace simulates the transaction of a replace change or a swap back and applies the collateral rules:
// removals the replaces list matches are expected; any other removal is collateral.
func (m *Mod) checkReplace(ctx context.Context, rt *modules.Runtime, b Backend, c *resource.Change, inst map[string]Pkg) (replaceCheck, error) {
	var res replaceCheck
	t, ok := b.(Transactor)
	if !ok {
		res.blocked = "replaces needs dnf"
		return res, nil
	}
	var sim Sim
	var err error
	var want string
	// dnf resolves a name it has no package for to a provider, so the swap must install the target by its exact name.
	exact := true
	expected := func(string) bool { return false }
	if isSwapBack(c) {
		target := pkgName(c)
		want = restoreOf(c)
		sim, err = t.SimulateSwap(ctx, target, want, TxOpts{AllowErasing: true})
		expected = func(n string) bool { return n == target }
	} else {
		item := itemOf(c)
		want = item.Name
		olds := installedOlds(item, inst)
		_, live := inst[item.Name]
		opts := txOpts(item)
		switch {
		case !live && len(olds) > 0:
			sim, err = t.SimulateSwap(ctx, olds[0], item.Name, opts)
			if err == nil && len(olds) > 1 {
				var rest []Pkg
				if rest, err = b.SimulateRemove(ctx, olds[1:]); err == nil {
					sim.Removed = append(sim.Removed, rest...)
				}
			}
		case !live:
			sim, err = t.SimulateInstall(ctx, []string{item.Name}, opts)
		case len(olds) > 0:
			sim.Removed, err = b.SimulateRemove(ctx, olds)
			exact = false
		default:
			return res, nil
		}
		expected = func(n string) bool { return permitted(item, n) }
	}
	if err != nil {
		var pe *ProtectedError
		if errors.As(err, &pe) {
			res.blocked = "collateral removal: " + strings.Join(pe.Names, ", ") + " protected by " + b.Name()
			return res, nil
		}
		return res, err
	}
	if slices.Contains(sim.Missing, want) || exact && !slices.Contains(sim.Installed, want) {
		res.missing = want
		return res, nil
	}
	seen := map[string]bool{}
	for _, p := range sim.Removed {
		if seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		res.removed = append(res.removed, p.Name)
		if expected(p.Name) {
			continue
		}
		if ip, ok := inst[p.Name]; ok {
			p.Essential, p.Priority, p.Held = ip.Essential, ip.Priority, ip.Held
		}
		res.collateral = append(res.collateral, p)
	}
	res.blocked, err = m.collateralBlock(ctx, rt, b, res.collateral, len(res.collateral), "replacing")
	return res, err
}

// collateralBlock applies the collateral rules: guarded, held and spec-installed packages always block;
// other collateral needs --allow-collateral in auto mode and stays under removal.max_collateral.
func (m *Mod) collateralBlock(ctx context.Context, rt *modules.Runtime, b Backend, collateral []Pkg, counted int, what string) (string, error) {
	if len(collateral) == 0 {
		return "", nil
	}
	kept, err := m.kept(ctx, rt, b)
	if err != nil {
		return "", err
	}
	maxCollateral := 5
	if rt.Config != nil {
		maxCollateral = rt.Config.Removal.MaxCollateral
	}
	var blockers []string
	for _, p := range collateral {
		switch why := guarded(rt, p); {
		case why != "":
			blockers = append(blockers, p.Name+" "+why)
		case p.Held:
			blockers = append(blockers, p.Name+" is held")
		case kept[baseName(p.Name)]:
			blockers = append(blockers, p.Name+" is installed by the spec")
		}
	}
	switch {
	case len(blockers) > 0:
		return "collateral removal: " + strings.Join(blockers, ", "), nil
	case counted > maxCollateral && !rt.Opts.AllowCollateral:
		return fmt.Sprintf("%s also takes %d other packages (max_collateral %d); use --allow-collateral", what, counted, maxCollateral), nil
	case counted > 0 && !rt.Opts.AllowCollateral && !rt.Opts.Interactive:
		return what + " also takes other packages; use --allow-collateral", nil
	}
	return "", nil
}

// previewReplace records the simulated replacement on the change; a target only a pending repo provides is
// checked again right before the transaction.
func (m *Mod) previewReplace(ctx context.Context, rt *modules.Runtime, b Backend, c *resource.Change) error {
	res, err := m.checkReplace(ctx, rt, b, c, m.installed)
	if err != nil {
		if errors.Is(err, runner.ErrSudoPassword) {
			c.Notes = append(c.Notes, "not simulated: "+err.Error())
			c.Deferred = append(c.Deferred, "replacement simulated")
			return nil
		}
		if reposPending(rt, itemOf(c)) {
			c.Detail = joinDetail(c.Detail, "resolved after repo setup")
			c.Deferred = append(c.Deferred, "replacement simulated after repo setup")
			return nil
		}
		c.Blocked = "dnf cannot resolve it: " + dnfProblem(err)
		return nil
	}
	switch {
	case res.missing != "" && !isSwapBack(c) && reposPending(rt, itemOf(c)):
		c.Detail = joinDetail(c.Detail, "resolved after repo setup")
		c.Deferred = append(c.Deferred, "replacement simulated after repo setup")
		return nil
	case res.missing != "":
		c.Blocked = "no package " + res.missing + " in the enabled repos"
		return nil
	}
	if len(res.removed) > 0 {
		c.Notes = append(c.Notes, "erases: "+strings.Join(res.removed, ", "))
	}
	for _, p := range res.collateral {
		c.Collateral = append(c.Collateral, p.Name)
	}
	sort.Strings(c.Collateral)
	if res.blocked != "" {
		c.Blocked = res.blocked
	}
	return nil
}

// checkAvailable simulates installing the missing packages, one transaction per set of options, so plan finds
// what apply could not install. A package only a pending repo provides is checked again before apply.
func (m *Mod) checkAvailable(ctx context.Context, rt *modules.Runtime, b Backend, cs []*resource.Change) {
	t, ok := b.(Transactor)
	if !ok || len(cs) == 0 {
		return
	}
	batches := map[string][]*resource.Change{}
	var keys []string
	for _, c := range cs {
		k := txOpts(itemOf(c)).key()
		if _, ok := batches[k]; !ok {
			keys = append(keys, k)
		}
		batches[k] = append(batches[k], c)
	}
	for _, k := range keys {
		m.simulateBatch(ctx, rt, t, batches[k], true)
	}
}

func (m *Mod) simulateBatch(ctx context.Context, rt *modules.Runtime, t Transactor, batch []*resource.Change, split bool) {
	names := make([]string, 0, len(batch))
	for _, c := range batch {
		names = append(names, itemOf(c).Name)
	}
	sim, err := t.SimulateInstall(ctx, names, txOpts(itemOf(batch[0])))
	switch {
	case errors.Is(err, runner.ErrSudoPassword):
		for _, c := range batch {
			c.Notes = append(c.Notes, "availability not checked: "+err.Error())
		}
		return
	case err != nil && split && len(batch) > 1:
		// One bad package fails the whole simulation; simulate each alone to find it.
		for _, c := range batch {
			m.simulateBatch(ctx, rt, t, []*resource.Change{c}, false)
		}
		return
	}
	for _, c := range batch {
		item := itemOf(c)
		missing := isMissing(sim.Missing, item.Name)
		switch {
		case (err != nil || missing) && reposPending(rt, item):
			c.Detail = joinDetail(c.Detail, "resolved after repo setup")
			c.Deferred = append(c.Deferred, "available after repo setup")
		case missing:
			c.Blocked = "no package " + item.Name + " in the enabled repos"
		case err != nil:
			c.Blocked = "dnf cannot install it: " + dnfProblem(err)
		}
	}
}

// isMissing matches a dnf "No match" argument to an install name; dnf may drop the "@" of a group.
func isMissing(missing []string, name string) bool {
	if slices.Contains(missing, name) {
		return true
	}
	g := strings.TrimPrefix(strings.TrimPrefix(name, "@"), "^")
	return strings.HasPrefix(name, "@") && (slices.Contains(missing, g) || slices.Contains(missing, "@"+g))
}

// dnfProblem is dnf's error on one line, without its command line hints.
func dnfProblem(err error) string {
	var ee *runner.ExitError
	text := err.Error()
	if errors.As(err, &ee) && strings.TrimSpace(ee.Stderr) != "" {
		text = ee.Stderr
	}
	var parts []string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || l == "Failed to resolve the transaction:" || strings.HasPrefix(l, "You can try to add to command line") || strings.HasPrefix(l, "--") || strings.HasPrefix(l, "(try to add") {
			continue
		}
		parts = append(parts, l)
	}
	s := strings.Join(parts, "; ")
	if len(s) > 400 {
		s = s[:400] + "..."
	}
	return s
}

// Precheck runs the checks a pending repo deferred: availability and the replacement simulation, after the
// package cache has been refreshed for the new repos.
func (m *Mod) Precheck(ctx context.Context, rt *modules.Runtime, c *resource.Change) error {
	b := m.Backend(rt)
	if err := b.Refresh(ctx, rt.Shared(sharedReposChanged) == true); err != nil {
		return err
	}
	rt.SetShared(sharedReposChanged, false)
	inst, err := b.Installed(ctx)
	if err != nil {
		return err
	}
	m.installed = inst
	if isSwapBack(c) || m.isReplace(c, inst) {
		res, err := m.checkReplace(ctx, rt, b, c, inst)
		switch {
		case err != nil:
			return fmt.Errorf("dnf cannot resolve it: %s", dnfProblem(err))
		case res.missing != "":
			return fmt.Errorf("no package %s in the enabled repos", res.missing)
		case res.blocked != "":
			return errors.New(res.blocked)
		case len(res.collateral) > 0 && !rt.Opts.AllowCollateral:
			// Interactive mode lets collateral through the rules; the plan could not show it, so ask now.
			names := make([]string, 0, len(res.collateral))
			for _, p := range res.collateral {
				names = append(names, p.Name)
			}
			if rt.Opts.Prompt == nil {
				return fmt.Errorf("it also removes %s; use --allow-collateral", strings.Join(names, ", "))
			}
			ok, err := rt.Opts.Prompt.Confirm(fmt.Sprintf("%s also removes %s. Continue?", c.Addr, strings.Join(names, ", ")), false)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("collateral removal declined: %s", strings.Join(names, ", "))
			}
		}
		return nil
	}
	t, ok := b.(Transactor)
	if !ok || c.Desired == nil || !needsInstall(c) {
		return nil
	}
	item := itemOf(c)
	sim, err := t.SimulateInstall(ctx, []string{item.Name}, txOpts(item))
	switch {
	case isMissing(sim.Missing, item.Name):
		return fmt.Errorf("no package %s in the enabled repos", item.Name)
	case err != nil:
		return fmt.Errorf("dnf cannot install it: %s", dnfProblem(err))
	}
	return nil
}

// releaseOwner names the repos.release entry that manages a release package, on dnf.
func releaseOwner(rt *modules.Runtime, name string) string {
	if rt.Spec == nil || !strings.HasPrefix(rt.Facts.SystemPM, "dnf") {
		return ""
	}
	for n, r := range rt.Spec.Repos.Release {
		if r.Package == name {
			return n
		}
	}
	return ""
}
