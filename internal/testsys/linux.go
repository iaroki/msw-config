package testsys

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"msw/internal/runner"
)

// LinuxUser is an account in the simulated host.
type LinuxUser struct {
	Primary string
	// Groups are supplementary groups.
	Groups []string
	Shell  string
}

// Unit is a systemd unit.
type Unit struct {
	// Enabled is what "systemctl is-enabled" prints: enabled, enabled-runtime, disabled, static, indirect, masked, ...
	Enabled string
	Active  bool
	// Crash makes the unit exit right after start, as a daemon missing a device does.
	Crash bool
	// Restart keeps a crashed unit in systemd's restart loop instead of failed.
	Restart bool
	// FailStart makes the start job fail, as a failing ExecStartPre does; systemctl still acts on other units.
	FailStart bool
	failed    bool
}

// start reports whether the start job succeeded.
func (u *Unit) start() bool {
	if u.FailStart {
		u.Active, u.failed = false, true
		return false
	}
	u.Active, u.failed = !u.Crash, u.Crash
	return true
}

func (u *Unit) stop() { u.Active, u.failed = false, false }

// states returns ActiveState and SubState as "systemctl show" prints them.
func (u *Unit) states() (string, string) {
	switch {
	case u.Active:
		return "active", "running"
	case u.failed && u.Restart:
		return "activating", "auto-restart"
	case u.failed:
		return "failed", "failed"
	}
	return "inactive", "dead"
}

// Provides lists what installing a package creates.
type Provides struct {
	Groups []string
	// Units are system units, created disabled and inactive.
	Units []string
	// Shells are binaries added to /etc/shells.
	Shells []string
}

// Linux is an in-memory Linux host with systemd: accounts, units and localization.
type Linux struct {
	mu sync.Mutex
	// Root stands in for "/" for files modules read directly and for "install" targets.
	Root      string
	Users     map[string]*LinuxUser
	Groups    map[string]bool
	Units     map[string]*Unit
	UserUnits map[string]*Unit
	Hostname  string
	Timezone  string
	Locale    string
	Keymap    string
	// Generated holds compiled locales as "locale -a" prints them.
	Generated map[string]bool
	// Provides maps package names to what they create once Installed reports them.
	Provides  map[string]Provides
	Installed func(name string) bool
	applied   map[string]bool
}

// NewLinux builds a Debian-like host under root with user "tester" and a few zones and locales.
func NewLinux(root string) (*Linux, error) {
	l := &Linux{
		Root:      root,
		Users:     map[string]*LinuxUser{"tester": {Primary: "tester", Groups: []string{"sudo"}, Shell: "/bin/bash"}},
		Groups:    map[string]bool{"root": true, "sudo": true, "users": true, "tester": true, "kvm": true, "audio": true, "video": true},
		Units:     map[string]*Unit{},
		UserUnits: map[string]*Unit{},
		Hostname:  "debian",
		Timezone:  "Etc/UTC",
		Locale:    "C.UTF-8",
		Keymap:    "us",
		Generated: map[string]bool{"C": true, "C.utf8": true, "POSIX": true},
		Provides:  map[string]Provides{},
		applied:   map[string]bool{},
	}
	files := map[string]string{
		"/etc/shells":                        "# /etc/shells: valid login shells\n/bin/sh\n/bin/bash\n/usr/bin/bash\n",
		"/etc/hosts":                         "127.0.0.1\tlocalhost\n127.0.1.1\tdebian\n\n::1\tlocalhost ip6-localhost ip6-loopback\n",
		"/etc/locale.gen":                    "# This file lists locales that you wish to have built.\n\n# de_DE.UTF-8 UTF-8\n# en_GB.UTF-8 UTF-8\n# en_US.UTF-8 UTF-8\n# uk_UA.UTF-8 UTF-8\n",
		"/etc/default/locale":                "LANG=C.UTF-8\n",
		"/bin/sh":                            "",
		"/bin/bash":                          "",
		"/usr/bin/bash":                      "",
		"/usr/share/zoneinfo/Etc/UTC":        "TZif",
		"/usr/share/zoneinfo/Europe/Kyiv":    "TZif",
		"/usr/share/zoneinfo/Europe/Berlin":  "TZif",
		"/usr/share/zoneinfo/America/Denver": "TZif",
	}
	for p, data := range files {
		if err := l.write(p, data); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func (l *Linux) path(p string) string { return filepath.Join(l.Root, p) }

func (l *Linux) write(p, data string) error {
	full := l.path(p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(data), 0o644)
}

// ReadFile returns a file under Root.
func (l *Linux) ReadFile(p string) string {
	data, _ := os.ReadFile(l.path(p))
	return string(data)
}

// Runner wraps next so package-provided groups, units and shells follow every command.
func (l *Linux) Runner(next runner.Runner) runner.Runner { return &syncRunner{l: l, next: next} }

type syncRunner struct {
	l    *Linux
	next runner.Runner
}

func (r *syncRunner) Run(ctx context.Context, c runner.Cmd) (runner.Output, error) {
	out, err := r.next.Run(ctx, c)
	r.l.mu.Lock()
	r.l.sync()
	r.l.mu.Unlock()
	return out, err
}

func (l *Linux) sync() {
	if l.Installed == nil {
		return
	}
	names := make([]string, 0, len(l.Provides))
	for n := range l.Provides {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := l.Provides[n]
		inst := l.Installed(n)
		switch {
		case inst && !l.applied[n]:
			for _, g := range p.Groups {
				l.Groups[g] = true
			}
			for _, u := range p.Units {
				if _, ok := l.Units[lxUnit(u)]; !ok {
					l.Units[lxUnit(u)] = &Unit{Enabled: "disabled"}
				}
			}
			for _, s := range p.Shells {
				_ = l.write(s, "")
				if !slices.Contains(l.shells(), s) {
					_ = l.write("/etc/shells", l.ReadFile("/etc/shells")+s+"\n")
				}
			}
			l.applied[n] = true
		case !inst && l.applied[n]:
			for _, u := range p.Units {
				delete(l.Units, lxUnit(u))
			}
			for _, s := range p.Shells {
				_ = os.Remove(l.path(s))
				var keep []string
				for _, line := range strings.Split(strings.TrimSuffix(l.ReadFile("/etc/shells"), "\n"), "\n") {
					if line != s {
						keep = append(keep, line)
					}
				}
				_ = l.write("/etc/shells", strings.Join(keep, "\n")+"\n")
			}
			l.applied[n] = false
		}
	}
}

func (l *Linux) shells() []string {
	var out []string
	for _, line := range strings.Split(l.ReadFile("/etc/shells"), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

func lxUnit(u string) string {
	if strings.Contains(u, ".") {
		return u
	}
	return u + ".service"
}

// Unit returns a copy of a system unit; ok is false when it does not exist.
func (l *Linux) Unit(name string) (Unit, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	u, ok := l.Units[lxUnit(name)]
	if !ok {
		return Unit{}, false
	}
	return *u, true
}

// MemberOf reports whether user is in group.
func (l *Linux) MemberOf(user, group string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	u, ok := l.Users[user]
	return ok && (u.Primary == group || slices.Contains(u.Groups, group))
}

// Shell returns a user's login shell.
func (l *Linux) Shell(user string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if u, ok := l.Users[user]; ok {
		return u.Shell
	}
	return ""
}

// Wire registers the account, systemd and localization commands on a fake runner.
func (l *Linux) Wire(f *runner.Fake) *runner.Fake {
	for name, fn := range map[string]func(runner.Cmd) (runner.Output, error){
		"id":            l.id,
		"getent":        l.getent,
		"usermod":       l.usermod,
		"gpasswd":       l.gpasswd,
		"systemctl":     l.systemctl,
		"hostnamectl":   l.hostnamectl,
		"hostname":      l.hostname,
		"timedatectl":   l.timedatectl,
		"localectl":     l.localectl,
		"locale":        l.localeList,
		"locale-gen":    l.localeGen,
		"update-locale": l.updateLocale,
		"install":       l.install,
	} {
		f.OnFunc(name, l.locked(fn))
	}
	return f
}

func (l *Linux) updateLocale(c runner.Cmd) (runner.Output, error) {
	for _, a := range c.Argv[1:] {
		if v, found := strings.CutPrefix(a, "LANG="); found {
			l.Locale = v
			if err := l.write("/etc/default/locale", "LANG="+v+"\n"); err != nil {
				return runner.Output{}, err
			}
		}
	}
	return lxOut("")
}

func (l *Linux) locked(fn func(runner.Cmd) (runner.Output, error)) func(runner.Cmd) (runner.Output, error) {
	return func(c runner.Cmd) (runner.Output, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.sync()
		return fn(c)
	}
}

func lxOut(s string) (runner.Output, error) { return runner.Output{Stdout: []byte(s)}, nil }

func lxFail(c runner.Cmd, code int, stdout, stderr string) (runner.Output, error) {
	return runner.Output{Stdout: []byte(stdout), Stderr: []byte(stderr), Code: code}, &runner.ExitError{Cmd: c.String(), Code: code, Stderr: stderr}
}

func (l *Linux) id(c runner.Cmd) (runner.Output, error) {
	name := c.Argv[len(c.Argv)-1]
	u, found := l.Users[name]
	if !found {
		return lxFail(c, 1, "", fmt.Sprintf("id: '%s': no such user\n", name))
	}
	return lxOut(strings.Join(append([]string{u.Primary}, u.Groups...), " ") + "\n")
}

func (l *Linux) getent(c runner.Cmd) (runner.Output, error) {
	if len(c.Argv) < 3 {
		return lxFail(c, 1, "", "getent: missing key\n")
	}
	var b strings.Builder
	missing := false
	for _, key := range c.Argv[2:] {
		switch c.Argv[1] {
		case "passwd":
			u, found := l.Users[key]
			if !found {
				missing = true
				continue
			}
			fmt.Fprintf(&b, "%s:x:1000:1000::/home/%s:%s\n", key, key, u.Shell)
		case "group":
			if !l.Groups[key] {
				missing = true
				continue
			}
			var members []string
			for _, n := range lxKeys(l.Users) {
				if slices.Contains(l.Users[n].Groups, key) {
					members = append(members, n)
				}
			}
			fmt.Fprintf(&b, "%s:x:1001:%s\n", key, strings.Join(members, ","))
		default:
			return lxFail(c, 1, "", "Unknown database: "+c.Argv[1]+"\n")
		}
	}
	if missing {
		return lxFail(c, 2, b.String(), "")
	}
	return lxOut(b.String())
}

func lxKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (l *Linux) usermod(c runner.Cmd) (runner.Output, error) {
	var groups []string
	shell := ""
	args := c.Argv[1:]
	for i := 0; i < len(args)-1; i++ {
		switch args[i] {
		case "-aG", "-a", "-G":
			if args[i] == "-a" {
				continue
			}
			i++
			groups = strings.Split(args[i], ",")
		case "-s":
			i++
			shell = args[i]
		}
	}
	name := args[len(args)-1]
	u, found := l.Users[name]
	if !found {
		return lxFail(c, 6, "", fmt.Sprintf("usermod: user '%s' does not exist\n", name))
	}
	for _, g := range groups {
		if !l.Groups[g] {
			return lxFail(c, 6, "", fmt.Sprintf("usermod: group '%s' does not exist\n", g))
		}
	}
	for _, g := range groups {
		if !slices.Contains(u.Groups, g) {
			u.Groups = append(u.Groups, g)
		}
	}
	if shell != "" {
		u.Shell = shell
	}
	return lxOut("")
}

func (l *Linux) gpasswd(c runner.Cmd) (runner.Output, error) {
	if len(c.Argv) != 4 || c.Argv[1] != "-d" {
		return lxFail(c, 2, "", "usage: gpasswd -d user group\n")
	}
	name, group := c.Argv[2], c.Argv[3]
	u, found := l.Users[name]
	if !found || !slices.Contains(u.Groups, group) {
		return lxFail(c, 3, "", fmt.Sprintf("gpasswd: user '%s' is not a member of '%s'\n", name, group))
	}
	u.Groups = slices.DeleteFunc(u.Groups, func(g string) bool { return g == group })
	return lxOut("Removing user " + name + " from group " + group + "\n")
}

func (l *Linux) systemctl(c runner.Cmd) (runner.Output, error) {
	units := l.Units
	var verb string
	var names []string
	now := false
	args := c.Argv[1:]
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--user":
			units = l.UserUnits
		case a == "--now":
			now = true
		case a == "-p":
			i++
		case strings.HasPrefix(a, "-"):
		case verb == "":
			verb = a
		default:
			names = append(names, a)
		}
	}
	if verb != "daemon-reload" && len(names) == 0 {
		return lxFail(c, 1, "", "Too few arguments.\n")
	}
	switch verb {
	case "daemon-reload":
		return lxOut("")
	case "is-enabled":
		u, found := units[lxUnit(names[0])]
		if !found {
			return lxFail(c, 4, "not-found\n", "")
		}
		switch u.Enabled {
		case "enabled", "enabled-runtime", "static", "indirect", "alias", "generated", "transient":
			return lxOut(u.Enabled + "\n")
		}
		return lxFail(c, 1, u.Enabled+"\n", "")
	case "is-active":
		active := "inactive"
		if u, found := units[lxUnit(names[0])]; found {
			active, _ = u.states()
		}
		if active != "active" {
			return lxFail(c, 3, active+"\n", "")
		}
		return lxOut("active\n")
	case "show":
		active, sub := "inactive", "dead"
		if u, found := units[lxUnit(names[0])]; found {
			active, sub = u.states()
		}
		return lxOut("ActiveState=" + active + "\nSubState=" + sub + "\n")
	case "list-unit-files":
		var b strings.Builder
		for _, n := range names {
			if u, found := units[lxUnit(n)]; found {
				fmt.Fprintf(&b, "%s %s enabled\n", lxUnit(n), u.Enabled)
			}
		}
		if b.Len() == 0 {
			return lxFail(c, 1, "", "")
		}
		return lxOut(b.String())
	}
	for _, n := range names {
		u, found := units[lxUnit(n)]
		if !found {
			return lxFail(c, 5, "", fmt.Sprintf("Failed to %s %s: Unit %s not found.\n", verb, n, lxUnit(n)))
		}
		if u.Enabled == "masked" && (verb == "enable" || verb == "start") {
			return lxFail(c, 1, "", fmt.Sprintf("Failed to %s %s: Unit %s is masked.\n", verb, n, lxUnit(n)))
		}
	}
	var failed strings.Builder
	start := func(n string, u *Unit) {
		if !u.Active && !u.start() {
			fmt.Fprintf(&failed, "Job for %s failed because the control process exited with error code.\n", lxUnit(n))
		}
	}
	for _, n := range names {
		u := units[lxUnit(n)]
		switch verb {
		case "enable":
			if u.Enabled == "disabled" || u.Enabled == "enabled-runtime" || u.Enabled == "linked" {
				u.Enabled = "enabled"
			}
			if now {
				start(n, u)
			}
		case "disable":
			if u.Enabled == "enabled" {
				u.Enabled = "disabled"
			}
			if now {
				u.stop()
			}
		case "start":
			start(n, u)
		case "stop":
			u.stop()
		default:
			return lxFail(c, 1, "", "Unknown command verb "+verb+".\n")
		}
	}
	if failed.Len() > 0 {
		return lxFail(c, 1, "", failed.String())
	}
	return lxOut("")
}

func (l *Linux) hostnamectl(c runner.Cmd) (runner.Output, error) {
	switch {
	case len(c.Argv) == 2 && c.Argv[1] == "hostname":
		return lxOut(l.Hostname + "\n")
	case len(c.Argv) == 3 && c.Argv[1] == "set-hostname":
		l.Hostname = c.Argv[2]
		return lxOut("")
	}
	return lxFail(c, 1, "", "unsupported hostnamectl call\n")
}

func (l *Linux) hostname(runner.Cmd) (runner.Output, error) { return lxOut(l.Hostname + "\n") }

func (l *Linux) timedatectl(c runner.Cmd) (runner.Output, error) {
	switch {
	case slices.Equal(c.Argv[1:], []string{"show", "-p", "Timezone", "--value"}):
		return lxOut(l.Timezone + "\n")
	case len(c.Argv) == 3 && c.Argv[1] == "set-timezone":
		if st, err := os.Stat(l.path("/usr/share/zoneinfo/" + c.Argv[2])); err != nil || st.IsDir() {
			return lxFail(c, 1, "", fmt.Sprintf("Failed to set time zone: Invalid or not installed time zone '%s'\n", c.Argv[2]))
		}
		l.Timezone = c.Argv[2]
		return lxOut("")
	}
	return lxFail(c, 1, "", "unsupported timedatectl call\n")
}

func (l *Linux) localectl(c runner.Cmd) (runner.Output, error) {
	switch {
	case len(c.Argv) == 2 && c.Argv[1] == "status":
		return lxOut(fmt.Sprintf("   System Locale: LANG=%s\n       VC Keymap: (unset)\n      X11 Layout: %s\n       X11 Model: pc105\n", l.Locale, l.Keymap))
	case len(c.Argv) == 3 && c.Argv[1] == "set-locale":
		v, found := strings.CutPrefix(c.Argv[2], "LANG=")
		if !found {
			return lxFail(c, 1, "", "Failed to issue method call: Invalid locale assignment\n")
		}
		l.Locale = v
		return lxOut("")
	case len(c.Argv) >= 3 && c.Argv[1] == "set-x11-keymap":
		l.Keymap = c.Argv[2]
		return lxOut("")
	}
	return lxFail(c, 1, "", "unsupported localectl call\n")
}

func (l *Linux) localeList(c runner.Cmd) (runner.Output, error) {
	if len(c.Argv) != 2 || c.Argv[1] != "-a" {
		return lxFail(c, 1, "", "unsupported locale call\n")
	}
	return lxOut(strings.Join(lxKeys(l.Generated), "\n") + "\n")
}

func (l *Linux) localeGen(runner.Cmd) (runner.Output, error) {
	for _, line := range strings.Split(l.ReadFile("/etc/locale.gen"), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		name, codeset, found := strings.Cut(f[0], ".")
		if found {
			name += "." + strings.ReplaceAll(strings.ToLower(codeset), "-", "")
		}
		l.Generated[name] = true
	}
	return lxOut("")
}

func (l *Linux) install(c runner.Cmd) (runner.Output, error) {
	args := c.Argv[1:]
	mode := os.FileMode(0o755)
	if len(args) >= 2 && args[0] == "-m" {
		var m uint32
		if _, err := fmt.Sscanf(args[1], "%o", &m); err != nil {
			return lxFail(c, 1, "", "install: invalid mode "+args[1]+"\n")
		}
		mode = os.FileMode(m)
		args = args[2:]
	}
	if len(args) != 2 {
		return lxFail(c, 1, "", "install: expected source and destination\n")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return lxFail(c, 1, "", "install: cannot stat '"+args[0]+"'\n")
	}
	dst := l.path(args[1])
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return runner.Output{}, err
	}
	return runner.Output{}, os.WriteFile(dst, data, mode)
}
