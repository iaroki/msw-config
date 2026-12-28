package testsys

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"msw/internal/runner"
)

type FlatpakApp struct {
	ID     string
	Scope  string
	Origin string
	Branch string
	Commit string
}

// Flatpak is an in-memory flatpak with system and user installations.
type Flatpak struct {
	mu      sync.Mutex
	Present bool
	Apps    []*FlatpakApp
	// Remotes maps scope -> remote name -> url.
	Remotes map[string]map[string]string
	// Disabled holds "scope/name" of disabled remotes, which cannot install.
	Disabled map[string]bool
	// Masks maps scope -> patterns.
	Masks map[string][]string
	// Latest is the commit an install or update deploys; default "latest".
	Latest map[string]string
	// Unavailable ids are not in any remote; installing one fails the whole install.
	Unavailable map[string]bool
	Updates     []string
	Unused      []string
}

func NewFlatpak() *Flatpak {
	return &Flatpak{Present: true, Remotes: map[string]map[string]string{"system": {}, "user": {}}, Masks: map[string][]string{}, Latest: map[string]string{}, Unavailable: map[string]bool{}, Disabled: map[string]bool{}}
}

// Binary answers rt.Binary for flatpak.
func (f *Flatpak) Binary(name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "flatpak" && f.Present {
		return "/usr/bin/flatpak", nil
	}
	return "", fmt.Errorf("%s not found in PATH", name)
}

// Wire registers the flatpak commands on a fake runner.
func (f *Flatpak) Wire(fk *runner.Fake) *runner.Fake {
	on := func(sub string, fn func(scope string, flags map[string]string, args []string) (string, error)) {
		fk.OnFunc("flatpak "+sub, func(c runner.Cmd) (runner.Output, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			scope, flags, args := parseFlatpakArgs(c.Argv[2:])
			out, err := fn(scope, flags, args)
			if err != nil {
				return runner.Output{Code: 1, Stderr: []byte(err.Error())}, &runner.ExitError{Cmd: c.String(), Code: 1, Stderr: err.Error()}
			}
			return runner.Output{Stdout: []byte(out)}, nil
		})
	}
	on("list", func(string, map[string]string, []string) (string, error) { return f.list(), nil })
	on("remotes", func(_ string, flags map[string]string, _ []string) (string, error) {
		_, d := flags["--show-disabled"]
		return f.remotes(d), nil
	})
	on("remote-add", f.remoteAdd)
	on("remote-modify", f.remoteModify)
	on("install", f.install)
	on("uninstall", f.uninstall)
	on("update", f.update)
	on("mask", f.mask)
	return fk
}

func parseFlatpakArgs(argv []string) (string, map[string]string, []string) {
	scope := "system"
	flags := map[string]string{}
	var args []string
	for _, a := range argv {
		switch {
		case a == "--user":
			scope = "user"
		case a == "--system":
			scope = "system"
		case strings.HasPrefix(a, "-"):
			k, v, _ := strings.Cut(a, "=")
			flags[k] = v
		default:
			args = append(args, a)
		}
	}
	return scope, flags, args
}

func (f *Flatpak) list() string {
	apps := append([]*FlatpakApp(nil), f.Apps...)
	sort.Slice(apps, func(i, j int) bool { return apps[i].ID+apps[i].Scope < apps[j].ID+apps[j].Scope })
	var b strings.Builder
	for _, a := range apps {
		commit := a.Commit
		if len(commit) > 12 {
			commit = commit[:12]
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\n", a.ID, a.Scope, a.Origin, a.Branch, commit)
	}
	return b.String()
}

// remotes lists like flatpak, which leaves out disabled remotes unless asked.
func (f *Flatpak) remotes(showDisabled bool) string {
	var b strings.Builder
	for _, scope := range []string{"system", "user"} {
		for _, n := range sortedKeys(f.Remotes[scope]) {
			opts := scope
			if f.Disabled[scope+"/"+n] {
				if !showDisabled {
					continue
				}
				opts += ",disabled"
			}
			fmt.Fprintf(&b, "%s\t%s\n", n, opts)
		}
	}
	return b.String()
}

func (f *Flatpak) remoteAdd(scope string, flags map[string]string, args []string) (string, error) {
	if len(args) != 2 {
		return "", fmt.Errorf("error: NAME and LOCATION must be specified")
	}
	if _, ok := f.Remotes[scope][args[0]]; ok {
		if _, quiet := flags["--if-not-exists"]; quiet {
			return "", nil
		}
		return "", fmt.Errorf("error: Remote %s already exists", args[0])
	}
	f.Remotes[scope][args[0]] = args[1]
	return "", nil
}

func (f *Flatpak) remoteModify(scope string, flags map[string]string, args []string) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("error: NAME must be specified")
	}
	if _, ok := f.Remotes[scope][args[0]]; !ok {
		return "", fmt.Errorf("error: Remote \"%s\" not found", args[0])
	}
	if _, ok := flags["--enable"]; ok {
		delete(f.Disabled, scope+"/"+args[0])
	}
	if _, ok := flags["--disable"]; ok {
		f.Disabled[scope+"/"+args[0]] = true
	}
	return "", nil
}

func (f *Flatpak) find(id, scope string) *FlatpakApp {
	for _, a := range f.Apps {
		if a.ID == id && a.Scope == scope {
			return a
		}
	}
	return nil
}

func (f *Flatpak) latest(id string) string {
	if c := f.Latest[id]; c != "" {
		return c
	}
	return "latest000000000000"
}

func (f *Flatpak) install(scope string, _ map[string]string, args []string) (string, error) {
	if len(args) < 2 {
		return "", fmt.Errorf("error: REMOTE and REF must be specified")
	}
	remote := args[0]
	if _, ok := f.Remotes[scope][remote]; !ok {
		return "", fmt.Errorf("error: No remote %s in the %s installation", remote, scope)
	}
	if f.Disabled[scope+"/"+remote] {
		return "", fmt.Errorf("error: Unable to load summary from remote %s: Can't fetch summary from disabled remote '%s'", remote, remote)
	}
	for _, r := range args[1:] {
		if id, _, _ := strings.Cut(r, "//"); f.Unavailable[id] {
			return "", fmt.Errorf("error: Nothing matches %s in remote %s", id, remote)
		}
	}
	for _, r := range args[1:] {
		id, branch, _ := strings.Cut(r, "//")
		if branch == "" {
			branch = "stable"
		}
		if f.find(id, scope) != nil {
			continue
		}
		f.Apps = append(f.Apps, &FlatpakApp{ID: id, Scope: scope, Origin: remote, Branch: branch, Commit: f.latest(id)})
	}
	return "", nil
}

func (f *Flatpak) uninstall(scope string, flags map[string]string, args []string) (string, error) {
	if _, ok := flags["--unused"]; ok {
		f.Unused = append(f.Unused, scope)
		return "", nil
	}
	for _, id := range args {
		if f.find(id, scope) == nil {
			return "", fmt.Errorf("error: %s/*unspecified*/*unspecified* not installed", id)
		}
	}
	f.Apps = slices.DeleteFunc(f.Apps, func(a *FlatpakApp) bool { return a.Scope == scope && slices.Contains(args, a.ID) })
	return "", nil
}

func (f *Flatpak) update(scope string, flags map[string]string, args []string) (string, error) {
	if c, ok := flags["--commit"]; ok {
		if len(args) != 1 {
			return "", fmt.Errorf("error: --commit needs exactly one ref")
		}
		a := f.find(args[0], scope)
		if a == nil {
			return "", fmt.Errorf("error: %s not installed", args[0])
		}
		a.Commit = c
		return "", nil
	}
	f.Updates = append(f.Updates, scope)
	return "", nil
}

func (f *Flatpak) mask(scope string, flags map[string]string, args []string) (string, error) {
	if len(args) == 0 {
		var b strings.Builder
		for _, p := range f.Masks[scope] {
			b.WriteString("  " + p + "\n")
		}
		return b.String(), nil
	}
	if _, ok := flags["--remove"]; ok {
		for _, p := range args {
			if !slices.Contains(f.Masks[scope], p) {
				return "", fmt.Errorf("error: No current mask matching %s", p)
			}
			f.Masks[scope] = slices.DeleteFunc(f.Masks[scope], func(x string) bool { return x == p })
		}
		return "", nil
	}
	for _, p := range args {
		if !slices.Contains(f.Masks[scope], p) {
			f.Masks[scope] = append(f.Masks[scope], p)
		}
	}
	return "", nil
}

// App returns an installed app by id and scope.
func (f *Flatpak) App(id, scope string) (FlatpakApp, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.find(id, scope); a != nil {
		return *a, true
	}
	return FlatpakApp{}, false
}

func (f *Flatpak) Masked(scope, pattern string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.Masks[scope], pattern)
}

func (f *Flatpak) Remote(scope, name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.Remotes[scope][name]
	return u, ok
}
