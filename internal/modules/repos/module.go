// Package repos manages external package sources: apt deb822 sources with keyrings,
// dnf repo files, release packages that ship repos, COPR projects and distro repos toggled on.
package repos

import (
	"context"
	"fmt"
	"regexp"
	"sort"

	"msw/internal/keys"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/spec"
)

// Address modules owned by Mod.
const (
	Apt     = "repos.apt"
	Dnf     = "repos.dnf"
	Copr    = "repos.copr"
	Enable  = "repos.enable"
	Release = "repos.release"
)

// SharedChanged is the runtime key set after any repo change; packages.system then forces a cache refresh.
const SharedChanged = "repos.changed"

const dnfPlugins = "dnf-plugins-core"

// Mod is the repos module.
type Mod struct {
	modules.Base
	// Root prefixes every system path; tests point it at a temp dir.
	Root string
	// Fetcher downloads keys; nil means HTTPS through rt.HTTP.
	Fetcher *keys.Fetcher

	keyCache map[string][]byte
	enabled  map[string]bool
	readFile func(string) ([]byte, error)
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string { return "repos" }
func (m *Mod) Owns() []string {
	return []string{Apt, Dnf, Copr, Enable, Release}
}
func (m *Mod) Rank() int { return modules.RankRepos }

func isDnf(pm string) bool { return pm == "dnf" || pm == "dnf5" }

func (m *Mod) Supported(rt *modules.Runtime) (bool, string) {
	if rt.Facts.OS != "linux" {
		return false, "no apt or dnf on " + rt.Facts.OS
	}
	if rt.Facts.SystemPM != "apt" && !isDnf(rt.Facts.SystemPM) {
		return false, "no supported system package manager (apt or dnf) found"
	}
	return true, ""
}

var (
	nameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	idRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._:@-]*$`)
	coprRe = regexp.MustCompile(`^@?[A-Za-z0-9_][A-Za-z0-9._-]*/[A-Za-z0-9_][A-Za-z0-9._+-]*$`)
)

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil {
		return ds, nil
	}
	r := rt.Spec.Repos
	pm := rt.Facts.SystemPM
	known := pm == "apt" || isDnf(pm)
	if pm == "apt" || !known {
		for _, name := range sortedKeys(r.Apt) {
			d, err := aptDesired(rt, name, r.Apt[name])
			if err != nil {
				return nil, err
			}
			ds.Resources = append(ds.Resources, d)
		}
	} else if len(r.Apt) > 0 {
		rt.Notice("repos.apt skipped: this system uses %s", pm)
	}
	if isDnf(pm) || !known {
		for _, name := range sortedKeys(r.Dnf) {
			d, err := dnfDesired(rt, name, r.Dnf[name])
			if err != nil {
				return nil, err
			}
			ds.Resources = append(ds.Resources, d)
		}
		for _, name := range sortedKeys(r.Release) {
			d, err := releaseDesired(name, r.Release[name])
			if err != nil {
				return nil, err
			}
			ds.Resources = append(ds.Resources, d)
		}
		for _, p := range r.Copr {
			if !coprRe.MatchString(p) {
				return nil, fmt.Errorf("repos.copr: %q must be owner/project", p)
			}
			ds.Resources = append(ds.Resources, &resource.Desired{Addr: resource.Addr(Copr, p), Attrs: resource.Attrs{}})
		}
		for _, id := range r.Enable {
			if !idRe.MatchString(id) {
				return nil, fmt.Errorf("repos.enable: %q is not a repo id", id)
			}
			ds.Resources = append(ds.Resources, &resource.Desired{Addr: resource.Addr(Enable, id), Attrs: resource.Attrs{"enabled": true}})
		}
	} else {
		for _, s := range []struct {
			mod string
			n   int
		}{{Dnf, len(r.Dnf)}, {Release, len(r.Release)}, {Copr, len(r.Copr)}, {Enable, len(r.Enable)}} {
			if s.n > 0 {
				rt.Notice("%s skipped: this system uses apt", s.mod)
			}
		}
	}
	if pm == "dnf" {
		plugin := resource.Addr("packages.system", dnfPlugins)
		for _, d := range ds.Resources {
			switch d.Addr.Module {
			case Copr:
				ds.Injections = append(ds.Injections, modules.Injection{Addr: plugin, From: d.Addr, Reason: "dnf copr needs " + dnfPlugins})
			case Enable:
				ds.Injections = append(ds.Injections, modules.Injection{Addr: plugin, From: d.Addr, Reason: "dnf config-manager needs " + dnfPlugins})
			}
		}
	}
	return ds, nil
}

func parseRequires(rs []string) ([]resource.Address, error) {
	var out []resource.Address
	for _, r := range rs {
		a, err := resource.ParseAddress(r)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func addSensitive(rt *modules.Runtime, a *spec.RepoAuth) {
	if rt.Secrets == nil || a == nil {
		return
	}
	if a.Password != "" {
		rt.Secrets.AddSensitive(a.Password)
		return
	}
	// Token-style auth puts the secret in the login.
	if a.Login != "" {
		rt.Secrets.AddSensitive(a.Login)
	}
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	m.enabled = nil
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	for _, a := range q.Addrs {
		var l *resource.Live
		var err error
		switch a.Module {
		case Apt:
			l, err = m.observeApt(a.ID)
		case Dnf:
			l, err = m.observeDnf(a.ID)
		case Copr:
			l, err = m.observeCopr(a.ID)
		case Enable:
			l, err = m.observeEnable(ctx, rt, a.ID)
		case Release:
			l, err = m.observeRelease(ctx, rt, a)
		default:
			l = &resource.Live{}
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a, err)
		}
		obs.Live[a] = l
	}
	return obs, nil
}

func (m *Mod) Plan(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	switch it.Addr.Module {
	case Apt:
		return m.planApt(ctx, rt, it)
	case Dnf:
		return m.planDnf(rt, it)
	case Copr:
		return m.planCopr(it)
	case Enable:
		return m.planEnable(rt, it)
	case Release:
		return m.planRelease(it)
	}
	return nil, fmt.Errorf("unknown address module %s", it.Addr.Module)
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		switch c.Action {
		case resource.Noop, resource.Adopt:
			out = append(out, modules.OK(c, c.NewState))
			continue
		case resource.Forget:
			out = append(out, modules.Forgotten(c))
			continue
		}
		var r resource.Result
		switch c.Addr.Module {
		case Apt:
			r = m.applyApt(ctx, rt, c)
		case Dnf:
			r = m.applyDnf(ctx, rt, c)
		case Copr:
			r = m.applyCopr(ctx, rt, c)
		case Enable:
			r = m.applyEnable(ctx, rt, c)
		case Release:
			r = m.applyRelease(ctx, rt, c)
		default:
			r = resource.Result{Addr: c.Addr, Err: fmt.Errorf("unknown address module %s", c.Addr.Module)}
		}
		out = append(out, r)
	}
	return out
}

func (m *Mod) fetchKey(ctx context.Context, rt *modules.Runtime, url string) ([]byte, error) {
	if data, ok := m.keyCache[url]; ok {
		return data, nil
	}
	f := keys.Fetcher{Client: rt.HTTP}
	if m.Fetcher != nil {
		f = *m.Fetcher
	}
	data, err := f.Fetch(ctx, url)
	if err != nil {
		return nil, err
	}
	if m.keyCache == nil {
		m.keyCache = map[string][]byte{}
	}
	m.keyCache[url] = data
	return data, nil
}

func sortedKeys[V any](mp map[string]V) []string {
	out := make([]string, 0, len(mp))
	for k := range mp {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func failed(c *resource.Change, err error) resource.Result {
	return resource.Result{Addr: c.Addr, Err: err}
}
