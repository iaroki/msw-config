package testsys

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"msw/internal/runner"
)

// ReleaseRPM is a release package file that a dnf install of a local file unpacks.
type ReleaseRPM struct {
	Package string
	// RepoFiles maps an absolute path to the .repo file content the package installs.
	RepoFiles map[string]string
}

// Fedora simulates the rpm database, repos and dnf5 transactions of a Fedora system for engine tests.
// Repo files land under Root, where the repos module reads them.
type Fedora struct {
	Root string

	mu        sync.Mutex
	Installed map[string]string
	User      map[string]bool
	Groups    map[string]bool
	// Hidden lists groups that are not user-visible; group list shows them only with --hidden.
	Hidden map[string]bool
	// Repos maps repo ids to their enabled flag.
	Repos map[string]bool
	// Offer maps each available package or "@group" to the repo id that has it; "" is always enabled.
	Offer map[string]string
	// From maps installed packages to the repo they came from.
	From map[string]string
	// Conflicts lists what installing a package erases; without --allowerasing the install fails.
	Conflicts map[string][]string
	// Provides maps a name to the package that provides it; dnf falls back to it when no package has the name.
	Provides map[string]string
	// Requires maps installed packages to what they need; removing a needed package removes its dependents.
	Requires map[string][]string
	// Releases maps a package file name to the release package it is.
	Releases map[string]ReleaseRPM
	// Files lists the files of installed packages (rpm -ql).
	Files map[string][]string
	// CPIO is what rpm2cpio prints for any package file.
	CPIO []byte
	// Imported counts rpm --import calls.
	Imported int
	// Excluded records the --exclude arguments of each install.
	Excluded [][]string
}

func NewFedora(root string) *Fedora {
	return &Fedora{Root: root, Installed: map[string]string{}, User: map[string]bool{}, Groups: map[string]bool{}, Hidden: map[string]bool{}, Repos: map[string]bool{},
		Offer: map[string]string{}, From: map[string]string{}, Conflicts: map[string][]string{}, Requires: map[string][]string{}, Provides: map[string]string{}, Releases: map[string]ReleaseRPM{}, Files: map[string][]string{}}
}

func ok(s string) (runner.Output, error) { return runner.Output{Stdout: []byte(s)}, nil }

func failCmd(c runner.Cmd, stdout, stderr string) (runner.Output, error) {
	return runner.Output{Code: 1, Stdout: []byte(stdout), Stderr: []byte(stderr)}, &runner.ExitError{Cmd: c.String(), Code: 1, Stderr: stderr}
}

func positional(argv []string) []string {
	return slices.DeleteFunc(slices.Clone(argv), func(a string) bool { return strings.HasPrefix(a, "-") })
}

func (f *Fedora) offered(name string) bool {
	repo, ok := f.Offer[name]
	return ok && (repo == "" || f.Repos[repo])
}

// resolve checks an install: arguments nothing matches, what --allowerasing erases, and a conflict without it.
func (f *Fedora) resolve(argv []string) (names, missing, erased []string, conflict string) {
	allow := slices.Contains(argv, "--allowerasing")
	for _, a := range positional(argv) {
		if strings.HasSuffix(a, ".rpm") {
			names = append(names, a)
			continue
		}
		if !f.offered(a) {
			if p := f.Provides[a]; p != "" && (f.offered(p) || f.Installed[p] != "") {
				names = append(names, p)
				continue
			}
			names = append(names, a)
			missing = append(missing, a)
			continue
		}
		names = append(names, a)
		for _, x := range f.Conflicts[a] {
			if _, ok := f.Installed[x]; !ok {
				continue
			}
			if !allow {
				conflict = "Problem: problem with installed package " + x + " conflicts with " + a + "\n"
			}
			erased = append(erased, x)
		}
	}
	return names, missing, erased, conflict
}

func noMatchMsg(missing []string) string {
	msg := "Failed to resolve the transaction:\n"
	for _, n := range missing {
		msg += "No match for argument: " + n + "\n"
	}
	return msg
}

func (f *Fedora) table(install, remove []string) string {
	b := "Package  Arch  Version  Repository  Size\nInstalling:\n"
	var again []string
	for _, n := range install {
		if _, ok := f.Installed[n]; ok {
			again = append(again, n)
			continue
		}
		b += " " + n + "  x86_64  1.0-1.fc45  updates  1 KiB\n"
	}
	if len(again) > 0 {
		b += "Reinstalling:\n"
		for _, n := range again {
			b += " " + n + "  x86_64  " + f.Installed[n] + "  updates  1 KiB\n   replacing " + n + "  x86_64  " + f.Installed[n] + "  updates  1 KiB\n"
		}
	}
	b += "Removing:\n"
	for _, n := range remove {
		b += " " + n + "  x86_64  " + f.Installed[n] + "  updates  1 KiB\n"
	}
	return b + "\nTransaction Summary:\nOperation aborted by the user.\n"
}

// dependents adds the installed packages that need any of names.
func (f *Fedora) dependents(names []string) []string {
	out := slices.Clone(names)
	for _, n := range sortedKeys(f.Installed) {
		if slices.Contains(out, n) {
			continue
		}
		for _, r := range f.Requires[n] {
			if slices.Contains(names, r) {
				out = append(out, n)
				break
			}
		}
	}
	return out
}

func (f *Fedora) install(name string) {
	if g, ok := strings.CutPrefix(name, "@"); ok {
		f.Groups[g] = true
		return
	}
	f.Installed[name] = "1.0-1.fc45"
	f.User[name] = true
	f.From[name] = f.Offer[name]
}

func (f *Fedora) remove(name string) {
	delete(f.Installed, name)
	delete(f.User, name)
	delete(f.From, name)
	for _, p := range f.Files[name] {
		_ = os.Remove(filepath.Join(f.Root, p))
	}
	delete(f.Files, name)
}

// installRelease unpacks a release package file: its repo files, enabled as shipped.
func (f *Fedora) installRelease(file string) bool {
	r, ok := f.Releases[path.Base(file)]
	if !ok {
		return false
	}
	f.Installed[r.Package] = "45-1"
	f.User[r.Package] = true
	f.From[r.Package] = "@commandline"
	var files []string
	for p, content := range r.RepoFiles {
		files = append(files, p)
		_ = os.MkdirAll(filepath.Join(f.Root, filepath.Dir(p)), 0o755)
		_ = os.WriteFile(filepath.Join(f.Root, p), []byte(content), 0o644)
		id := ""
		for _, l := range strings.Split(content, "\n") {
			l = strings.TrimSpace(l)
			switch {
			case strings.HasPrefix(l, "["):
				id = strings.Trim(l, "[]")
				f.Repos[id] = true
			case l == "enabled=0" && id != "":
				f.Repos[id] = false
			}
		}
	}
	sort.Strings(files)
	f.Files[r.Package] = files
	return true
}

// Wire registers the commands on a fake runner.
func (f *Fedora) Wire(fk *runner.Fake) *runner.Fake {
	on := func(prefix string, fn func(c runner.Cmd) (runner.Output, error)) {
		fk.OnFunc(prefix, func(c runner.Cmd) (runner.Output, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return fn(c)
		})
	}
	on("rpm -qa", func(runner.Cmd) (runner.Output, error) {
		var b strings.Builder
		for _, n := range sortedKeys(f.Installed) {
			b.WriteString(n + "\t0:" + f.Installed[n] + "\n")
		}
		return ok(b.String())
	})
	on("rpm -q --whatprovides", func(c runner.Cmd) (runner.Output, error) {
		return failCmd(c, "no package provides "+c.Argv[len(c.Argv)-1]+"\n", "")
	})
	on("rpm -q --qf", func(c runner.Cmd) (runner.Output, error) {
		n := c.Argv[len(c.Argv)-1]
		if v, ok := f.Installed[n]; ok {
			return runner.Output{Stdout: []byte(n + "\t0:" + v + "\n")}, nil
		}
		return failCmd(c, "package "+n+" is not installed\n", "")
	})
	on("rpm -ql", func(c runner.Cmd) (runner.Output, error) {
		return ok(strings.Join(f.Files[c.Argv[len(c.Argv)-1]], "\n") + "\n")
	})
	on("rpm --import", func(runner.Cmd) (runner.Output, error) { f.Imported++; return ok("") })
	on("rpm2cpio", func(runner.Cmd) (runner.Output, error) { return runner.Output{Stdout: f.CPIO}, nil })
	on("dnf5 versionlock list", func(runner.Cmd) (runner.Output, error) { return ok("") })
	on("dnf5 repoquery --userinstalled", func(runner.Cmd) (runner.Output, error) {
		return ok(strings.Join(sortedKeys(f.User), "\n"))
	})
	on("dnf5 repoquery --installed", func(runner.Cmd) (runner.Output, error) {
		var b strings.Builder
		for _, n := range sortedKeys(f.Installed) {
			b.WriteString(n + "\t" + f.From[n] + "\n")
		}
		return ok(b.String())
	})
	on("dnf5 group list", func(c runner.Cmd) (runner.Output, error) {
		b := "ID  Name  Installed\n"
		for _, g := range sortedKeys(f.Groups) {
			if f.Hidden[g] && !slices.Contains(c.Argv, "--hidden") {
				continue
			}
			b += g + "  Some Group  yes\n"
		}
		return ok(b)
	})
	on("dnf5 environment list", func(runner.Cmd) (runner.Output, error) { return ok("ID  Name  Installed\n") })
	on("dnf5 repolist", func(runner.Cmd) (runner.Output, error) {
		b := "repo id  repo name\n"
		for _, id := range sortedKeys(f.Repos) {
			if f.Repos[id] {
				b += id + "  " + id + "\n"
			}
		}
		return ok(b)
	})
	on("dnf5 config-manager setopt", func(c runner.Cmd) (runner.Output, error) {
		id, v, _ := strings.Cut(c.Argv[len(c.Argv)-1], ".enabled=")
		f.Repos[id] = v == "1"
		return ok("")
	})
	on("dnf5 makecache", func(runner.Cmd) (runner.Output, error) { return ok("") })
	on("dnf5 mark user", func(c runner.Cmd) (runner.Output, error) {
		for _, n := range positional(c.Argv[3:]) {
			f.User[n] = true
		}
		return ok("")
	})
	on("dnf5 install", func(c runner.Cmd) (runner.Output, error) {
		names, missing, erased, conflict := f.resolve(c.Argv[2:])
		switch {
		case len(missing) > 0:
			return failCmd(c, "", noMatchMsg(missing))
		case conflict != "":
			return failCmd(c, "", "Failed to resolve the transaction:\n"+conflict)
		}
		var ex []string
		for _, a := range c.Argv {
			if x, ok := strings.CutPrefix(a, "--exclude="); ok {
				ex = append(ex, x)
			}
		}
		f.Excluded = append(f.Excluded, ex)
		for _, x := range erased {
			f.remove(x)
		}
		for _, n := range names {
			if strings.HasSuffix(n, ".rpm") {
				if !f.installRelease(n) {
					return failCmd(c, "", "Error: unknown package file "+n+"\n")
				}
				continue
			}
			f.install(n)
		}
		return ok("")
	})
	on("dnf5 install --assumeno", func(c runner.Cmd) (runner.Output, error) {
		names, missing, erased, conflict := f.resolve(c.Argv[3:])
		switch {
		case len(missing) > 0:
			return failCmd(c, "", noMatchMsg(missing))
		case conflict != "":
			return failCmd(c, "", "Failed to resolve the transaction:\n"+conflict)
		}
		return failCmd(c, f.table(names, erased), "")
	})
	swap := func(c runner.Cmd, apply bool) (runner.Output, error) {
		pos := positional(c.Argv[2:])
		old := pos[0]
		opts := slices.DeleteFunc(slices.Clone(c.Argv[2:]), func(a string) bool { return !strings.HasPrefix(a, "-") })
		names, missing, erased, _ := f.resolve(append(opts, pos[1]))
		if len(missing) > 0 {
			return failCmd(c, "", noMatchMsg(missing))
		}
		name := names[0]
		var remove []string
		if name != old {
			remove = append(remove, old)
		}
		remove = append(remove, slices.DeleteFunc(erased, func(x string) bool { return x == old })...)
		if !apply {
			return failCmd(c, f.table([]string{name}, remove), "")
		}
		for _, x := range remove {
			f.remove(x)
		}
		f.install(name)
		return ok("")
	}
	on("dnf5 swap --assumeno", func(c runner.Cmd) (runner.Output, error) { return swap(c, false) })
	on("dnf5 swap -y", func(c runner.Cmd) (runner.Output, error) { return swap(c, true) })
	on("dnf5 remove --assumeno", func(c runner.Cmd) (runner.Output, error) {
		return failCmd(c, f.table(nil, f.dependents(positional(c.Argv[3:]))), "")
	})
	on("dnf5 remove -y", func(c runner.Cmd) (runner.Output, error) {
		for _, n := range f.dependents(positional(c.Argv[3:])) {
			f.remove(n)
		}
		return ok("")
	})
	return fk
}
