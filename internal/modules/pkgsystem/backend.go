// Package pkgsystem manages distro packages with apt or dnf.
package pkgsystem

import (
	"context"
	"path"
	"strings"
)

type Pkg struct {
	Name      string
	Version   string
	Essential bool
	Priority  string
	Held      bool
}

// Req is one install request.
type Req struct {
	Name string
	// Version is exact (already resolved from a pin), or empty.
	Version string
	// File is a downloaded package file (from a source URL).
	File      string
	URL       string
	Downgrade bool
}

// Provider maps names that no installed package carries (dnf provides, apt virtual packages) to the
// installed package that provides them, such as vim to vim-enhanced on Fedora.
type Provider interface {
	WhatProvides(ctx context.Context, names []string) (map[string]string, error)
}

// Grouper lists installed comps groups (dnf) by lowercase id and name; environment groups are keyed "^id" and "^name".
type Grouper interface {
	Groups(ctx context.Context, environments bool) (map[string]bool, error)
}

// TxOpts are options of one dnf transaction; items with different options never share a transaction.
type TxOpts struct {
	AllowErasing bool
	// WeakDeps overrides install_weak_deps; nil keeps the system setting.
	WeakDeps *bool
	Exclude  []string
}

// Args are the dnf arguments for the options.
func (o TxOpts) Args() []string {
	var a []string
	if o.AllowErasing {
		a = append(a, "--allowerasing")
	}
	if o.WeakDeps != nil {
		v := "False"
		if *o.WeakDeps {
			v = "True"
		}
		a = append(a, "--setopt=install_weak_deps="+v)
	}
	for _, x := range o.Exclude {
		a = append(a, "--exclude="+x)
	}
	return a
}

func (o TxOpts) key() string { return strings.Join(o.Args(), " ") }

// Sim is a simulated transaction: what it would remove, and the arguments nothing in the enabled repos matches.
type Sim struct {
	Removed   []Pkg
	Installed []string
	Missing   []string
}

// Transactor runs and simulates transactions with options (dnf).
type Transactor interface {
	InstallWith(ctx context.Context, reqs []Req, o TxOpts) error
	// Swap removes old and installs r in one transaction.
	Swap(ctx context.Context, old string, r Req, o TxOpts) error
	SimulateInstall(ctx context.Context, names []string, o TxOpts) (Sim, error)
	SimulateSwap(ctx context.Context, old, name string, o TxOpts) (Sim, error)
}

// ProtectedError is a removal the package manager refuses because it would take protected packages with it.
type ProtectedError struct {
	Names []string
	Err   error
}

func (e *ProtectedError) Error() string { return e.Err.Error() }
func (e *ProtectedError) Unwrap() error { return e.Err }

type Backend interface {
	Name() string
	Installed(ctx context.Context) (map[string]Pkg, error)
	Refresh(ctx context.Context, force bool) error
	Install(ctx context.Context, reqs []Req) error
	Remove(ctx context.Context, names []string, purge bool) error
	SimulateRemove(ctx context.Context, names []string) ([]Pkg, error)
	Hold(ctx context.Context, names []string, on bool) error
	ResolveVersion(ctx context.Context, name, pattern string) (string, error)
	Autoremove(ctx context.Context) error
	// Upgrade upgrades every package except exclude; full allows apt full-upgrade.
	Upgrade(ctx context.Context, exclude []string, full bool) error
	// UpgradePackages upgrades only the named installed packages.
	UpgradePackages(ctx context.Context, names []string) error
	// MarkManual makes packages count as installed on request, so autoremove keeps them.
	MarkManual(ctx context.Context, names []string) error
	// Manual lists packages installed on request (for import).
	Manual(ctx context.Context) ([]string, error)
	Compare(a, b string) int
	// URLInstallDirect reports whether the backend installs from a URL itself (dnf).
	URLInstallDirect() bool
}

// MatchVersion matches an installed version against a pin glob; the epoch is optional.
func MatchVersion(pattern, version string) bool {
	if pattern == "" {
		return true
	}
	if ok, _ := path.Match(pattern, version); ok {
		return true
	}
	if !strings.Contains(pattern, ":") {
		if _, v, found := strings.Cut(version, ":"); found {
			ok, _ := path.Match(pattern, v)
			return ok
		}
	}
	return false
}
