package pkgsystem

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"msw/internal/runner"
)

type Apt struct {
	Run runner.Runner
	// CacheTTL skips "apt-get update" when the package lists are newer.
	CacheTTL time.Duration
	// CacheAge returns how old the package lists are; defaults to listsAge of /var/lib/apt/lists.
	CacheAge  func() time.Duration
	refreshed bool
}

var aptEnv = []string{"DEBIAN_FRONTEND=noninteractive"}

// aptGet is an apt-get command line that never prompts and keeps config files the admin changed.
func aptGet(verb string, args ...string) []string {
	argv := []string{"apt-get", verb, "-y", "-q", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}
	return append(argv, args...)
}

func (a *Apt) Name() string            { return "apt" }
func (a *Apt) Compare(x, y string) int { return CompareDeb(x, y) }
func (a *Apt) URLInstallDirect() bool  { return false }

func (a *Apt) run(ctx context.Context, sudo, mutates bool, argv ...string) ([]byte, error) {
	out, err := a.Run.Run(ctx, runner.Cmd{Argv: argv, Sudo: sudo, Mutates: mutates, Env: aptEnv})
	return out.Stdout, err
}

func (a *Apt) Installed(ctx context.Context) (map[string]Pkg, error) {
	out, err := a.run(ctx, false, false, "dpkg-query", "-W", "-f=${Package}\t${db:Status-Abbrev}\t${Version}\t${Essential}\t${Priority}\n")
	if err != nil {
		return nil, err
	}
	pkgs := ParseDpkgQuery(out)
	held, err := a.run(ctx, false, false, "apt-mark", "showhold")
	if err != nil {
		return nil, err
	}
	for _, n := range lines(held) {
		n = baseName(n)
		if p, ok := pkgs[n]; ok {
			p.Held = true
			pkgs[n] = p
		}
	}
	return pkgs, nil
}

// baseName drops the ":arch" qualifier apt prints for foreign-architecture packages.
func baseName(name string) string {
	n, _, _ := strings.Cut(name, ":")
	return n
}

// ParseDpkgQuery parses dpkg-query -W output with the fields msw requests.
func ParseDpkgQuery(out []byte) map[string]Pkg {
	pkgs := map[string]Pkg{}
	for _, l := range lines(out) {
		f := strings.Split(l, "\t")
		if len(f) < 3 {
			continue
		}
		if !strings.HasPrefix(f[1], "ii") && !strings.HasPrefix(f[1], "hi") {
			continue
		}
		p := Pkg{Name: f[0], Version: f[2]}
		if len(f) > 3 {
			p.Essential = f[3] == "yes"
		}
		if len(f) > 4 {
			p.Priority = f[4]
		}
		pkgs[p.Name] = p
	}
	return pkgs
}

func (a *Apt) cacheAge() time.Duration {
	if a.CacheAge != nil {
		return a.CacheAge()
	}
	return listsAge(AptListsDir)
}

// AptListsDir holds the downloaded package indexes.
var AptListsDir = "/var/lib/apt/lists"

// listsAge is the time since apt last stored a changed index. Index mtimes come from the server's
// Last-Modified, so the lists dir mtime (set when apt renames a fresh index in) is the better clock.
// An empty lists dir, as container images ship, never counts as fresh.
func listsAge(dir string) time.Duration {
	const stale = time.Duration(math.MaxInt64)
	st, err := os.Stat(dir)
	if err != nil {
		return stale
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return stale
	}
	newest, indexes := st.ModTime(), 0
	for _, e := range ents {
		if e.IsDir() || !strings.Contains(e.Name(), "_Packages") {
			continue
		}
		indexes++
		if info, err := e.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	if indexes == 0 {
		return stale
	}
	return time.Since(newest)
}

func (a *Apt) Refresh(ctx context.Context, force bool) error {
	if a.refreshed && !force {
		return nil
	}
	if !force && a.CacheTTL > 0 && a.cacheAge() < a.CacheTTL {
		a.refreshed = true
		return nil
	}
	if _, err := a.run(ctx, true, true, "apt-get", "update", "-q"); err != nil {
		return err
	}
	a.refreshed = true
	return nil
}

func (a *Apt) Install(ctx context.Context, reqs []Req) error {
	if len(reqs) == 0 {
		return nil
	}
	argv := aptGet("install")
	for _, r := range reqs {
		if r.Downgrade {
			argv = append(argv, "--allow-downgrades")
			break
		}
	}
	for _, r := range reqs {
		switch {
		case r.File != "":
			argv = append(argv, r.File)
		case r.Version != "":
			argv = append(argv, r.Name+"="+r.Version)
		default:
			argv = append(argv, r.Name)
		}
	}
	_, err := a.run(ctx, true, true, argv...)
	return err
}

func (a *Apt) Remove(ctx context.Context, names []string, purge bool) error {
	if len(names) == 0 {
		return nil
	}
	argv := []string{"apt-get", "remove", "-y", "-q"}
	if purge {
		argv = append(argv, "--purge")
	}
	_, err := a.run(ctx, true, true, append(argv, names...)...)
	return err
}

func (a *Apt) SimulateRemove(ctx context.Context, names []string) ([]Pkg, error) {
	out, err := a.run(ctx, false, false, append([]string{"apt-get", "-s", "remove", "--purge"}, names...)...)
	if err != nil {
		return nil, err
	}
	return ParseAptSimulate(out), nil
}

// ParseAptSimulate reads "Remv name [version]" and "Purg name [version]" lines.
func ParseAptSimulate(out []byte) []Pkg {
	var res []Pkg
	seen := map[string]bool{}
	for _, l := range lines(out) {
		if !strings.HasPrefix(l, "Remv ") && !strings.HasPrefix(l, "Purg ") {
			continue
		}
		f := strings.Fields(l)
		if len(f) < 2 || seen[f[1]] {
			continue
		}
		seen[f[1]] = true
		p := Pkg{Name: f[1]}
		if len(f) > 2 {
			p.Version = strings.Trim(f[2], "[]")
		}
		res = append(res, p)
	}
	return res
}

func (a *Apt) Hold(ctx context.Context, names []string, on bool) error {
	if len(names) == 0 {
		return nil
	}
	verb := "unhold"
	if on {
		verb = "hold"
	}
	_, err := a.run(ctx, true, true, append([]string{"apt-mark", verb}, names...)...)
	return err
}

// MarkManual marks the auto-installed packages among names as manually installed.
func (a *Apt) MarkManual(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	out, err := a.run(ctx, false, false, append([]string{"apt-mark", "showauto"}, names...)...)
	if err != nil {
		return err
	}
	if auto := lines(out); len(auto) > 0 {
		_, err = a.run(ctx, true, true, append([]string{"apt-mark", "manual"}, auto...)...)
	}
	return err
}

func (a *Apt) ResolveVersion(ctx context.Context, name, pattern string) (string, error) {
	out, err := a.run(ctx, false, false, "apt-cache", "madison", name)
	if err != nil {
		return "", err
	}
	var best string
	for _, l := range lines(out) {
		f := strings.Split(l, "|")
		if len(f) < 2 || strings.TrimSpace(f[0]) != name {
			continue
		}
		v := strings.TrimSpace(f[1])
		if MatchVersion(pattern, v) && (best == "" || CompareDeb(v, best) > 0) {
			best = v
		}
	}
	if best == "" {
		return "", fmt.Errorf("no version of %s matches %q (apt-cache madison)", name, pattern)
	}
	return best, nil
}

func (a *Apt) Autoremove(ctx context.Context) error {
	_, err := a.run(ctx, true, true, "apt-get", "autoremove", "--purge", "-y", "-q")
	return err
}

// Upgrade holds exclude for the duration, since apt-get upgrade has no exclude option.
func (a *Apt) Upgrade(ctx context.Context, exclude []string, full bool) error {
	if err := a.Refresh(ctx, true); err != nil {
		return err
	}
	if err := a.Hold(ctx, exclude, true); err != nil {
		return err
	}
	verb := "upgrade"
	if full {
		verb = "full-upgrade"
	}
	_, upErr := a.run(ctx, true, true, aptGet(verb)...)
	if err := a.Hold(ctx, exclude, false); err != nil && upErr == nil {
		return err
	}
	return upErr
}

func (a *Apt) UpgradePackages(ctx context.Context, names []string) error {
	if err := a.Refresh(ctx, true); err != nil {
		return err
	}
	_, err := a.run(ctx, true, true, aptGet("install", append([]string{"--only-upgrade"}, names...)...)...)
	return err
}

func lines(b []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		if l := strings.TrimRight(sc.Text(), "\r"); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// InstallerStatus is the dpkg status the Debian installer left behind; its packages are the base system.
var InstallerStatus = "/var/log/installer/initial-status.gz"

func (a *Apt) Manual(ctx context.Context) ([]string, error) {
	out, err := a.run(ctx, false, false, "apt-mark", "showmanual")
	if err != nil {
		return nil, err
	}
	manual := lines(out)
	out, err = a.run(ctx, false, false, "dpkg-query", "-W", "-f", "${db:Status-Abbrev}\t${Package}\t${Priority}\t${Pre-Depends}, ${Depends}, ${Recommends}\n")
	if err != nil {
		return nil, err
	}
	needed, prio := ParseDependencies(out)
	base := installerPackages(InstallerStatus)
	skipPrio := map[string]bool{"required": true, "important": true}
	if base == nil {
		skipPrio["standard"] = true
	}
	var names []string
	for _, n := range manual {
		short := baseName(n)
		if needed[short] || base[short] || skipPrio[prio[short]] {
			continue
		}
		names = append(names, n)
	}
	return names, nil
}

// ParseDependencies reads installed packages' priorities and every package another one depends on or recommends.
func ParseDependencies(out []byte) (needed map[string]bool, prio map[string]string) {
	needed, prio = map[string]bool{}, map[string]string{}
	for _, l := range lines(out) {
		f := strings.SplitN(l, "\t", 4)
		if len(f) < 4 || (!strings.HasPrefix(f[0], "ii") && !strings.HasPrefix(f[0], "hi")) {
			continue
		}
		prio[f[1]] = f[2]
		for dep := range strings.SplitSeq(f[3], ",") {
			for alt := range strings.SplitSeq(dep, "|") {
				name := strings.TrimSpace(alt)
				if i := strings.IndexAny(name, " (:"); i >= 0 {
					name = name[:i]
				}
				if name != "" && name != f[1] {
					needed[name] = true
				}
			}
		}
	}
	return needed, prio
}

func installerPackages(path string) map[string]bool {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil
	}
	set := map[string]bool{}
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		if n, ok := strings.CutPrefix(sc.Text(), "Package: "); ok {
			set[strings.TrimSpace(n)] = true
		}
	}
	return set
}

func (a *Apt) WhatProvides(ctx context.Context, names []string) (map[string]string, error) {
	res, err := a.run(ctx, false, false, "dpkg-query", "-W", "-f", "${db:Status-Abbrev}\t${Package}\t${Provides}\n")
	if err != nil {
		return nil, err
	}
	return ParseProvides(res, names), nil
}

// ParseProvides maps each wanted name to the first installed package that provides it.
func ParseProvides(out []byte, names []string) map[string]string {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	res := map[string]string{}
	for _, l := range lines(out) {
		f := strings.SplitN(l, "\t", 3)
		if len(f) < 3 || (!strings.HasPrefix(f[0], "ii") && !strings.HasPrefix(f[0], "hi")) {
			continue
		}
		for prov := range strings.SplitSeq(f[2], ",") {
			name := strings.TrimSpace(prov)
			if i := strings.IndexAny(name, " (:"); i >= 0 {
				name = name[:i]
			}
			if want[name] && res[name] == "" {
				res[name] = f[1]
			}
		}
	}
	return res
}
