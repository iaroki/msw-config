package pkgsystem

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"msw/internal/runner"
)

type Dnf struct {
	Run runner.Runner
	// Bin is "dnf" or "dnf5"; V5 selects dnf5 syntax.
	Bin       string
	V5        bool
	refreshed bool
}

func (d *Dnf) Name() string            { return d.bin() }
func (d *Dnf) Compare(x, y string) int { return CompareRPM(x, y) }
func (d *Dnf) URLInstallDirect() bool  { return true }

func (d *Dnf) bin() string {
	if d.Bin != "" {
		return d.Bin
	}
	return "dnf"
}

func (d *Dnf) run(ctx context.Context, sudo, mutates bool, argv ...string) ([]byte, error) {
	out, err := d.Run.Run(ctx, runner.Cmd{Argv: argv, Sudo: sudo, Mutates: mutates})
	return out.Stdout, err
}

func (d *Dnf) Installed(ctx context.Context) (map[string]Pkg, error) {
	out, err := d.run(ctx, false, false, "rpm", "-qa", "--qf", "%{NAME}\t%{EPOCHNUM}:%{VERSION}-%{RELEASE}\n")
	if err != nil {
		return nil, err
	}
	pkgs := ParseRPMQuery(out)
	locks, err := d.run(ctx, false, false, d.bin(), "versionlock", "list", "-q")
	if err == nil {
		for _, n := range ParseVersionlock(locks) {
			if p, ok := pkgs[n]; ok {
				p.Held = true
				pkgs[n] = p
			}
		}
	}
	return pkgs, nil
}

// ParseRPMQuery parses "name\tepoch:version-release" lines; a zero epoch is dropped.
func ParseRPMQuery(out []byte) map[string]Pkg {
	pkgs := map[string]Pkg{}
	for _, l := range lines(out) {
		name, ver, ok := strings.Cut(l, "\t")
		if !ok || name == "gpg-pubkey" {
			continue
		}
		ver = strings.TrimPrefix(ver, "0:")
		if prev, ok := pkgs[name]; ok && CompareRPM(prev.Version, ver) >= 0 {
			continue
		}
		pkgs[name] = Pkg{Name: name, Version: ver}
	}
	return pkgs
}

// ParseVersionlock reads locked package names from "dnf versionlock list": dnf5 prints "Package name: x"
// records, dnf4 prints "name-epoch:version-release.*" lines. dnf4 "!" lines are excludes, not locks.
func ParseVersionlock(out []byte) []string {
	var names []string
	for _, l := range lines(out) {
		l = strings.TrimSpace(l)
		if n, ok := strings.CutPrefix(l, "Package name:"); ok {
			names = append(names, strings.TrimSpace(n))
			continue
		}
		if strings.HasPrefix(l, "#") || strings.HasPrefix(l, "!") || strings.ContainsAny(l, " \t=") {
			continue
		}
		nevr := strings.TrimSuffix(l, ".*")
		i := strings.LastIndex(nevr, "-")
		if i <= 0 {
			continue
		}
		if j := strings.LastIndex(nevr[:i], "-"); j > 0 {
			names = append(names, nevr[:j])
		}
	}
	return names
}

func (d *Dnf) Refresh(ctx context.Context, force bool) error {
	if d.refreshed && !force {
		return nil
	}
	if !force {
		d.refreshed = true
		return nil
	}
	_, err := d.run(ctx, true, true, d.bin(), "makecache", "-q")
	if err == nil {
		d.refreshed = true
	}
	return err
}

func (d *Dnf) Install(ctx context.Context, reqs []Req) error {
	return d.InstallWith(ctx, reqs, TxOpts{})
}

// reqSpec is the dnf argument for a request.
func reqSpec(r Req) string {
	switch {
	case r.URL != "":
		return r.URL
	case r.File != "":
		return r.File
	case r.Version != "":
		return r.Name + "-" + r.Version
	}
	return r.Name
}

func (d *Dnf) InstallWith(ctx context.Context, reqs []Req, o TxOpts) error {
	var up, down []string
	for _, r := range reqs {
		if r.Downgrade {
			down = append(down, reqSpec(r))
		} else {
			up = append(up, reqSpec(r))
		}
	}
	for _, tx := range []struct {
		verb  string
		specs []string
	}{{"install", up}, {"downgrade", down}} {
		if len(tx.specs) == 0 {
			continue
		}
		argv := append(append([]string{d.bin(), tx.verb, "-y", "-q"}, o.Args()...), tx.specs...)
		if _, err := d.run(ctx, true, true, argv...); err != nil {
			return err
		}
	}
	return nil
}

func (d *Dnf) Swap(ctx context.Context, old string, r Req, o TxOpts) error {
	argv := append(append([]string{d.bin(), "swap", "-y", "-q", noCleanDeps}, o.Args()...), old, reqSpec(r))
	_, err := d.run(ctx, true, true, argv...)
	return err
}

func (d *Dnf) SimulateInstall(ctx context.Context, names []string, o TxOpts) (Sim, error) {
	return d.simulate(ctx, append(append([]string{d.bin(), "install", "--assumeno"}, o.Args()...), names...))
}

func (d *Dnf) SimulateSwap(ctx context.Context, old, name string, o TxOpts) (Sim, error) {
	return d.simulate(ctx, append(append([]string{d.bin(), "swap", "--assumeno", noCleanDeps}, o.Args()...), old, name))
}

// simulate runs a transaction with --assumeno, which exits non-zero even when it resolves; the output tells.
func (d *Dnf) simulate(ctx context.Context, argv []string) (Sim, error) {
	out, err := d.Run.Run(ctx, runner.Cmd{Argv: argv, Sudo: true})
	text := append(append([]byte(nil), out.Stdout...), out.Stderr...)
	sim := Sim{Removed: ParseDnfErased(text), Installed: ParseDnfInstalled(text), Missing: ParseNoMatch(text)}
	if err != nil && len(sim.Missing) == 0 && !resolved(text) {
		return sim, err
	}
	return sim, nil
}

// resolved reports output of a transaction dnf resolved before --assumeno declined it, or found nothing to do.
func resolved(out []byte) bool {
	s := string(out)
	return strings.Contains(s, "Transaction Summary") || strings.Contains(s, "Operation aborted") || strings.Contains(s, "Nothing to do")
}

var noMatchRes = []*regexp.Regexp{
	regexp.MustCompile(`No match for argument:\s*(\S+)`),
	regexp.MustCompile(`No package (\S+) available`),
}

var noGroupRe = regexp.MustCompile(`(?:Module or Group|Group|Environment) '([^']+)' (?:is not available|does not exist|not found)`)

// ParseNoMatch lists the arguments a dnf transaction found nothing for; groups are returned with their "@".
func ParseNoMatch(out []byte) []string {
	var names []string
	add := func(n string) {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, l := range lines(out) {
		for _, re := range noMatchRes {
			if m := re.FindStringSubmatch(l); m != nil {
				add(strings.TrimSuffix(m[1], "."))
			}
		}
		if m := noGroupRe.FindStringSubmatch(l); m != nil {
			add("@" + strings.TrimPrefix(m[1], "@"))
		}
	}
	return names
}

var rpmArches = []string{"noarch", "x86_64", "i686", "aarch64", "ppc64le", "s390x", "armv7hl", "riscv64", "src"}

// ParseDnfErased reads every package a transaction takes away: the Removing sections, and packages an install
// obsoletes, listed as "replacing <name>" under it (dnf5 "replacing name arch version ...", dnf4 "replacing name.arch version").
// dnf5 also lists the old version of an upgrade or reinstall as "replacing"; a package that stays installed is not erased.
func ParseDnfErased(out []byte) []Pkg {
	res := ParseDnfTransaction(out)
	seen := map[string]bool{}
	for _, p := range res {
		seen[p.Name] = true
	}
	for _, n := range ParseDnfInstalled(out) {
		seen[n] = true
	}
	for _, l := range lines(out) {
		f := strings.Fields(l)
		if len(f) < 3 || !strings.EqualFold(f[0], "replacing") {
			continue
		}
		name, version := f[1], f[2]
		if slices.Contains(rpmArches, f[2]) {
			if len(f) > 3 {
				version = f[3]
			}
		} else if i := strings.LastIndex(name, "."); i > 0 && slices.Contains(rpmArches, name[i+1:]) {
			name = name[:i]
		}
		if !seen[name] {
			seen[name] = true
			res = append(res, Pkg{Name: name, Version: version})
		}
	}
	return res
}

// noCleanDeps keeps dnf remove from also removing unused dependencies; autoremove does that when enabled.
const noCleanDeps = "--setopt=clean_requirements_on_remove=0"

func (d *Dnf) Remove(ctx context.Context, names []string, _ bool) error {
	if len(names) == 0 {
		return nil
	}
	_, err := d.run(ctx, true, true, append([]string{d.bin(), "remove", "-y", "-q", noCleanDeps}, names...)...)
	return err
}

// SimulateRemove runs "dnf remove --assumeno", which needs root on dnf4 and always exits non-zero.
func (d *Dnf) SimulateRemove(ctx context.Context, names []string) ([]Pkg, error) {
	out, err := d.Run.Run(ctx, runner.Cmd{Argv: append([]string{d.bin(), "remove", "--assumeno", noCleanDeps}, names...), Sudo: true})
	text := append(append([]byte(nil), out.Stdout...), out.Stderr...)
	pkgs := ParseDnfTransaction(text)
	if err != nil && len(pkgs) == 0 {
		if protected := ParseProtected(text); len(protected) > 0 {
			return nil, &ProtectedError{Names: protected, Err: err}
		}
		return nil, err
	}
	return pkgs, nil
}

// ParseProtected reads the packages a dnf transaction refuses to remove:
// "Problem: The operation would result in removing the following protected packages: sudo".
func ParseProtected(out []byte) []string {
	var names []string
	for _, l := range lines(out) {
		if _, list, ok := strings.Cut(l, "the following protected packages:"); ok {
			for _, n := range strings.Split(list, ",") {
				if n = strings.TrimSpace(n); n != "" && !slices.Contains(names, n) {
					names = append(names, n)
				}
			}
		}
	}
	return names
}

// ParseDnfTransaction reads package names from the Removing sections of a dnf transaction table.
// Unused dependencies are left out: they are autoremove, not collateral. Group sections list group names, not packages.
// dnf4 wraps a long name onto its own line.
func ParseDnfTransaction(out []byte) []Pkg {
	return parseDnfSections(out, func(h string) bool {
		return strings.HasPrefix(h, "removing") && !strings.Contains(h, "unused") && !strings.Contains(h, "group")
	})
}

// ParseDnfInstalled lists the packages a transaction installs, upgrades, reinstalls or downgrades.
func ParseDnfInstalled(out []byte) []string {
	var names []string
	for _, p := range parseDnfSections(out, func(h string) bool {
		for _, v := range []string{"installing", "upgrading", "reinstalling", "downgrading"} {
			if strings.HasPrefix(h, v) && !strings.Contains(h, "group") && !strings.Contains(h, "environment") {
				return true
			}
		}
		return false
	}) {
		names = append(names, p.Name)
	}
	return names
}

// parseDnfSections reads the package lines of the transaction table sections whose lowercased header matches.
func parseDnfSections(out []byte, match func(header string) bool) []Pkg {
	var res []Pkg
	seen := map[string]bool{}
	in := false
	wrapped := ""
	for _, l := range lines(out) {
		t := strings.TrimSpace(l)
		low := strings.ToLower(t)
		if !strings.HasPrefix(l, " ") {
			in = strings.HasSuffix(low, ":") && match(strings.TrimSuffix(low, ":"))
			wrapped = ""
			continue
		}
		if !in || strings.HasPrefix(low, "replacing") {
			continue
		}
		f := strings.Fields(t)
		if len(f) == 1 {
			wrapped = f[0]
			continue
		}
		name, version := "", ""
		switch {
		case wrapped != "" && len(f) >= 2:
			name, version = wrapped, f[1]
		case len(f) >= 3:
			name, version = f[0], f[2]
		}
		wrapped = ""
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		res = append(res, Pkg{Name: name, Version: version})
	}
	return res
}

func (d *Dnf) Hold(ctx context.Context, names []string, on bool) error {
	if len(names) == 0 {
		return nil
	}
	verb := "delete"
	if on {
		verb = "add"
	}
	_, err := d.run(ctx, true, true, append([]string{d.bin(), "versionlock", verb}, names...)...)
	return err
}

func (d *Dnf) MarkManual(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	user, err := d.userInstalled(ctx)
	if err != nil {
		return err
	}
	// dnf5 mark asks for confirmation like a transaction.
	argv := []string{d.bin(), "mark", "install", "-y"}
	if d.V5 {
		argv = []string{d.bin(), "mark", "user", "-y"}
	}
	var todo []string
	for _, n := range names {
		if !slices.Contains(user, n) {
			todo = append(todo, n)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	_, err = d.run(ctx, true, true, append(argv, todo...)...)
	return err
}

func (d *Dnf) userInstalled(ctx context.Context) ([]string, error) {
	out, err := d.run(ctx, false, false, d.bin(), "repoquery", "--userinstalled", "-q", "--qf", "%{name}\n")
	if err != nil {
		return nil, err
	}
	return uniqueLines(out), nil
}

func (d *Dnf) ResolveVersion(ctx context.Context, name, pattern string) (string, error) {
	out, err := d.run(ctx, false, false, d.bin(), "repoquery", "-q", "--qf", "%{epoch}:%{version}-%{release}\n", name)
	if err != nil {
		return "", err
	}
	var best string
	for _, l := range lines(out) {
		v := strings.TrimPrefix(strings.TrimSpace(l), "0:")
		if MatchVersion(pattern, v) && (best == "" || CompareRPM(v, best) > 0) {
			best = v
		}
	}
	if best == "" {
		return "", fmt.Errorf("no version of %s matches %q (dnf repoquery)", name, pattern)
	}
	return best, nil
}

func (d *Dnf) Autoremove(ctx context.Context) error {
	_, err := d.run(ctx, true, true, d.bin(), "autoremove", "-y", "-q")
	return err
}

func (d *Dnf) Upgrade(ctx context.Context, exclude []string, _ bool) error {
	argv := []string{d.bin(), "upgrade", "-y", "-q", "--refresh"}
	for _, x := range exclude {
		argv = append(argv, "--exclude="+x)
	}
	_, err := d.run(ctx, true, true, argv...)
	return err
}

func (d *Dnf) UpgradePackages(ctx context.Context, names []string) error {
	_, err := d.run(ctx, true, true, append([]string{d.bin(), "upgrade", "-y", "-q", "--refresh"}, names...)...)
	return err
}

func (d *Dnf) Manual(ctx context.Context) ([]string, error) {
	user, err := d.userInstalled(ctx)
	if err != nil {
		return nil, err
	}
	out, err := d.run(ctx, false, false, d.bin(), "repoquery", "--installed", "--leaves", "-q", "--qf", "%{name}\n")
	if err != nil {
		return user, nil
	}
	leaves := map[string]bool{}
	for _, n := range uniqueLines(out) {
		leaves[n] = true
	}
	var names []string
	for _, n := range user {
		if leaves[n] {
			names = append(names, n)
		}
	}
	return names, nil
}

func uniqueLines(out []byte) []string {
	seen := map[string]bool{}
	var names []string
	for _, l := range lines(out) {
		if l = strings.TrimSpace(l); l != "" && !seen[l] {
			seen[l] = true
			names = append(names, l)
		}
	}
	return names
}

func (d *Dnf) WhatProvides(ctx context.Context, names []string) (map[string]string, error) {
	out := map[string]string{}
	for _, n := range names {
		res, err := d.run(ctx, false, false, "rpm", "-q", "--whatprovides", "--qf", "%{NAME}\n", n)
		if err != nil {
			continue
		}
		if l := lines(res); len(l) > 0 {
			out[n] = strings.TrimSpace(l[0])
		}
	}
	return out, nil
}

// Groups lists installed groups; dnf4 lists environment groups with them, dnf5 needs a second query.
func (d *Dnf) Groups(ctx context.Context, environments bool) (map[string]bool, error) {
	if !d.V5 {
		out, err := d.run(ctx, false, false, d.bin(), "group", "list", "--installed", "--hidden", "--ids", "-q")
		if err != nil {
			return nil, err
		}
		return ParseGroups(out, false), nil
	}
	out, err := d.run(ctx, false, false, d.bin(), "group", "list", "--installed", "--hidden", "-q")
	if err != nil {
		return nil, err
	}
	groups := ParseGroups(out, false)
	if environments {
		out, err := d.run(ctx, false, false, d.bin(), "environment", "list", "--installed", "-q")
		if err != nil {
			return nil, err
		}
		maps.Copy(groups, ParseGroups(out, true))
	}
	return groups, nil
}

var dnf4Group = regexp.MustCompile(`^\s+(.+) \(([^()\s]+)\)(?: \[[^]]*\])?$`)

// ParseGroups reads installed groups by lowercase id and name, from dnf4 "group list --installed --ids"
// ("   Development Tools (development-tools)" under "Installed Groups:") or a dnf5 group or environment table
// ("development-tools  Development Tools  yes"). Environment groups, from a dnf4 "Installed Environment Groups:"
// section or a table read with env set, are keyed with a "^" prefix.
func ParseGroups(out []byte, env bool) map[string]bool {
	groups := map[string]bool{}
	add := func(id, name string) {
		prefix := ""
		if env {
			prefix = "^"
		}
		groups[prefix+strings.ToLower(id)] = true
		groups[prefix+strings.ToLower(name)] = true
	}
	for _, l := range lines(out) {
		if !strings.HasPrefix(l, " ") && strings.HasSuffix(l, ":") {
			env = strings.Contains(strings.ToLower(l), "environment")
			continue
		}
		if m := dnf4Group.FindStringSubmatch(l); m != nil {
			add(m[2], m[1])
			continue
		}
		f := strings.Fields(l)
		if len(f) >= 3 && f[len(f)-1] == "yes" && f[0] != "ID" {
			add(f[0], strings.Join(f[1:len(f)-1], " "))
		}
	}
	return groups
}
