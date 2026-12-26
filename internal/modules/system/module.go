// Package system manages machine singletons on Linux with systemd: hostname, timezone, locale and keymap.
package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
)

const Module = "system"

// Setting IDs, the part after "system:".
const (
	Hostname = "hostname"
	Timezone = "timezone"
	Locale   = "locale"
	Keymap   = "keymap"
)

type Mod struct {
	modules.Base
	// Root prefixes host files read directly (/etc/hosts, /etc/locale.gen, zoneinfo); empty means "/".
	Root string
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankSystem }

func (m *Mod) Supported(rt *modules.Runtime) (bool, string) {
	if rt.Facts.OS != "linux" {
		return false, "needs Linux, not " + rt.Facts.OS
	}
	if !rt.Facts.Systemd {
		return false, "needs systemd"
	}
	return true, ""
}

func addr(id string) resource.Address { return resource.Addr(Module, id) }

func (m *Mod) path(p string) string { return filepath.Join(m.Root, p) }

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil || rt.Spec.System == nil {
		return ds, nil
	}
	s := rt.Spec.System
	for _, kv := range [][2]string{{Hostname, s.Hostname}, {Timezone, s.Timezone}, {Locale, s.Locale}, {Keymap, s.Keymap}} {
		if kv[1] != "" {
			ds.Resources = append(ds.Resources, &resource.Desired{Addr: addr(kv[0]), Attrs: resource.Attrs{"value": kv[1]}, Data: kv[1]})
		}
	}
	if s.Locale != "" && rpmFamily(rt) {
		if lang := langOf(s.Locale); lang != "" {
			ds.Injections = append(ds.Injections, modules.Injection{
				Addr:   resource.Addr("packages.system", "glibc-langpack-"+lang),
				From:   addr(Locale),
				Reason: "locale " + s.Locale + " needs its langpack",
			})
		}
	}
	return ds, nil
}

func debianFamily(rt *modules.Runtime) bool { return rt.Facts.Is("debian") }

func rpmFamily(rt *modules.Runtime) bool { return rt.Facts.Is("fedora", "rhel", "centos") }

// langOf returns the language of a locale ("en" for en_US.UTF-8), or "" for C and POSIX.
func langOf(locale string) string {
	base, _, _ := strings.Cut(locale, ".")
	base, _, _ = strings.Cut(base, "@")
	if base == "C" || base == "POSIX" {
		return ""
	}
	lang, _, _ := strings.Cut(base, "_")
	return lang
}

func (m *Mod) hostsSync(rt *modules.Runtime) bool {
	if !debianFamily(rt) {
		return false
	}
	if rt.Spec != nil && rt.Spec.System != nil && rt.Spec.System.HostsSync != nil {
		return *rt.Spec.System.HostsSync
	}
	return true
}

// live is an observed setting plus the files that back it.
type live struct {
	Value string
	// Hosts is /etc/hosts when it is kept in sync with the hostname.
	Hosts      string
	HostsCheck bool
	// LocaleGen is /etc/locale.gen on Debian; Generated lists compiled locales, normalized.
	LocaleGen   string
	LocaleCheck bool
	Generated   map[string]bool
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	var status *localeStatus
	getStatus := func() (*localeStatus, error) {
		if status != nil {
			return status, nil
		}
		out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"localectl", "status"}})
		if err != nil {
			return nil, err
		}
		status = parseLocaleStatus(string(out.Stdout))
		return status, nil
	}
	for _, a := range q.Addrs {
		l := &live{}
		switch a.ID {
		case Hostname:
			v, err := m.hostname(ctx, rt)
			if err != nil {
				return nil, err
			}
			l.Value = v
			if m.hostsSync(rt) {
				l.Hosts, l.HostsCheck = m.read("/etc/hosts"), true
			}
		case Timezone:
			out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"timedatectl", "show", "-p", "Timezone", "--value"}})
			if err != nil {
				return nil, err
			}
			l.Value = strings.TrimSpace(string(out.Stdout))
		case Locale:
			if debianFamily(rt) {
				l.Value = parseDefaultLocale(m.read("/etc/default/locale"))
			}
			if l.Value == "" {
				st, err := getStatus()
				if err != nil {
					return nil, err
				}
				l.Value = st.Lang
			}
			if debianFamily(rt) {
				gen, err := m.generated(ctx, rt)
				if err != nil {
					return nil, err
				}
				l.LocaleGen, l.LocaleCheck, l.Generated = m.read("/etc/locale.gen"), true, gen
			}
		case Keymap:
			st, err := getStatus()
			if err != nil {
				return nil, err
			}
			l.Value = st.X11Layout
		default:
			obs.Live[a] = &resource.Live{}
			continue
		}
		obs.Live[a] = &resource.Live{Exists: true, Attrs: resource.Attrs{"value": l.Value}, Data: l}
	}
	return obs, nil
}

func (m *Mod) read(p string) string {
	data, err := os.ReadFile(m.path(p))
	if err != nil {
		return ""
	}
	return string(data)
}

func (m *Mod) hostname(ctx context.Context, rt *modules.Runtime) (string, error) {
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"hostnamectl", "hostname"}})
	if err != nil {
		out, err = rt.Cmd(ctx, runner.Cmd{Argv: []string{"hostname"}})
		if err != nil {
			return "", err
		}
	}
	return strings.TrimSpace(string(out.Stdout)), nil
}

func (m *Mod) generated(ctx context.Context, rt *modules.Runtime) (map[string]bool, error) {
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"locale", "-a"}})
	if err != nil {
		return nil, err
	}
	gen := map[string]bool{}
	for line := range strings.SplitSeq(string(out.Stdout), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			gen[normLocale(line)] = true
		}
	}
	return gen, nil
}

// normLocale matches "locale -a" spelling: en_US.UTF-8 and en_US.utf8 are the same locale.
func normLocale(l string) string {
	name, codeset, ok := strings.Cut(l, ".")
	if !ok {
		return l
	}
	mod := ""
	if i := strings.IndexByte(codeset, '@'); i >= 0 {
		codeset, mod = codeset[:i], codeset[i:]
	}
	return name + "." + strings.ReplaceAll(strings.ToLower(codeset), "-", "") + mod
}

type localeStatus struct {
	Lang      string
	X11Layout string
}

func parseLocaleStatus(out string) *localeStatus {
	st := &localeStatus{}
	inLocale := false
	for line := range strings.SplitSeq(out, "\n") {
		key, val, hasKey := strings.Cut(line, ":")
		val = strings.TrimSpace(val)
		if hasKey && strings.TrimSpace(key) != "" {
			key = strings.TrimSpace(key)
			inLocale = key == "System Locale"
			if key == "X11 Layout" && val != "(unset)" && val != "n/a" {
				st.X11Layout = val
			}
		} else {
			val = strings.TrimSpace(line)
		}
		if inLocale {
			if v, ok := strings.CutPrefix(val, "LANG="); ok {
				st.Lang = v
			}
		}
	}
	return st
}

func parseDefaultLocale(data string) string {
	for line := range strings.SplitSeq(data, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "LANG="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}

var (
	hostnameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,62})(\.[A-Za-z0-9]([A-Za-z0-9-]{0,62}))*$`)
	localeRe   = regexp.MustCompile(`^[A-Za-z0-9_.@-]+$`)
	keymapRe   = regexp.MustCompile(`^[A-Za-z0-9_,+()-]+$`)
)

func (m *Mod) validate(id, v string) error {
	switch id {
	case Hostname:
		if len(v) > 253 || !hostnameRe.MatchString(v) {
			return fmt.Errorf("%q is not a valid hostname", v)
		}
	case Timezone:
		if strings.HasPrefix(v, "/") || strings.Contains(v, "..") {
			return fmt.Errorf("%q is not a timezone name", v)
		}
		if st, err := os.Stat(m.path(filepath.Join("/usr/share/zoneinfo", v))); err != nil || st.IsDir() {
			return fmt.Errorf("timezone %q is not in /usr/share/zoneinfo", v)
		}
	case Locale:
		if !localeRe.MatchString(v) {
			return fmt.Errorf("%q is not a locale name", v)
		}
	case Keymap:
		if !keymapRe.MatchString(v) {
			return fmt.Errorf("%q is not an X11 keymap layout", v)
		}
	}
	return nil
}

func liveOf(l *resource.Live) *live {
	if l != nil && l.Data != nil {
		return l.Data.(*live)
	}
	return &live{}
}

func (m *Mod) Plan(_ context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	if it.Desired == nil {
		c := modules.ThreeWay(it, true, nil)
		if c.Action == resource.Delete {
			c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
			c.Detail = "removed from spec; the system keeps its current value"
		}
		return c, nil
	}
	want := it.Desired.Data.(string)
	if err := m.validate(it.Addr.ID, want); err != nil {
		return nil, err
	}
	lv := liveOf(it.Live)
	var diff []resource.AttrDiff
	var extra []string
	if lv.Value != want {
		diff = append(diff, resource.AttrDiff{Name: it.Addr.ID, Old: lv.Value, New: want})
	}
	switch it.Addr.ID {
	case Hostname:
		if lv.HostsCheck {
			if h := rewriteHosts(lv.Hosts, want); h != lv.Hosts {
				diff = append(diff, resource.AttrDiff{Name: "/etc/hosts", Old: hostsLine(lv.Hosts), New: "127.0.1.1 " + strings.Join(hostsNames(want), " ")})
				extra = append(extra, "/etc/hosts")
			}
		}
	case Locale:
		_, regen, err := localeGen(lv, want)
		if err != nil {
			return nil, err
		}
		if regen {
			diff = append(diff, resource.AttrDiff{Name: "generated", Old: "false", New: "true"})
			extra = append(extra, "locale-gen")
		}
	}
	c := modules.ThreeWay(it, len(diff) == 0, diff)
	switch c.Action {
	case resource.Adopt:
		c.Detail = "already " + want
		c.NewState = record(it.State, lv.Value, want)
	case resource.Update, resource.Create, resource.Recreate:
		c.Label = "set"
		parts := []string{}
		if lv.Value != want {
			parts = append(parts, orUnset(lv.Value)+" -> "+want)
		}
		c.Detail = strings.Join(append(parts, extra...), ", ")
		if _, set := it.State["value"]; set && it.State.String("value") != lv.Value {
			c.Drift = true
		}
	case resource.Noop:
		if it.InState {
			c.NewState = record(it.State, lv.Value, want)
		}
	}
	return c, nil
}

func orUnset(v string) string {
	if v == "" {
		return "(unset)"
	}
	return v
}

// record keeps the value from before msw first managed the setting.
func record(st resource.Attrs, liveValue, want string) resource.Attrs {
	return resource.Attrs{"value": want, "previous": previous(st, liveValue)}
}

func previous(st resource.Attrs, liveValue string) string {
	if _, ok := st["previous"]; ok {
		return st.String("previous")
	}
	return liveValue
}

func hostsNames(h string) []string {
	if short, _, ok := strings.Cut(h, "."); ok {
		return []string{h, short}
	}
	return []string{h}
}

func hostsLine(data string) string {
	for line := range strings.SplitSeq(data, "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == "127.0.1.1" {
			return strings.Join(f, " ")
		}
	}
	return "(none)"
}

// rewriteHosts points the 127.0.1.1 line at the hostname, adding one after 127.0.0.1 if missing.
func rewriteHosts(data, host string) string {
	want := "127.0.1.1\t" + strings.Join(hostsNames(host), " ")
	lines := strings.Split(data, "\n")
	for i, line := range lines {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "127.0.1.1" {
			continue
		}
		if slices.Equal(f[1:], hostsNames(host)) {
			return data
		}
		lines[i] = want
		return strings.Join(lines, "\n")
	}
	for i, line := range lines {
		if f := strings.Fields(line); len(f) > 0 && f[0] == "127.0.0.1" {
			out := append(append(append([]string{}, lines[:i+1]...), want), lines[i+1:]...)
			return strings.Join(out, "\n")
		}
	}
	if data != "" && !strings.HasSuffix(data, "\n") {
		data += "\n"
	}
	return data + want + "\n"
}

// localeGen returns /etc/locale.gen with want enabled and whether locale-gen must run; C and POSIX are built in.
func localeGen(lv *live, want string) (string, bool, error) {
	if !lv.LocaleCheck || langOf(want) == "" {
		return lv.LocaleGen, false, nil
	}
	gen, err := enableLocaleGen(lv.LocaleGen, want)
	if err != nil {
		return "", false, err
	}
	return gen, gen != lv.LocaleGen || !lv.Generated[normLocale(want)], nil
}

// enableLocaleGen uncomments the locale's line in /etc/locale.gen, or appends one.
func enableLocaleGen(data, locale string) (string, error) {
	lines := strings.Split(data, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		commented := strings.HasPrefix(t, "#")
		f := strings.Fields(strings.TrimSpace(strings.TrimPrefix(t, "#")))
		if len(f) != 2 || f[0] != locale {
			continue
		}
		if !commented {
			return data, nil
		}
		lines[i] = f[0] + " " + f[1]
		return strings.Join(lines, "\n"), nil
	}
	_, codeset, ok := strings.Cut(locale, ".")
	if !ok {
		return "", fmt.Errorf("locale %s is not in /etc/locale.gen; spell it with a codeset, e.g. %s.UTF-8", locale, locale)
	}
	codeset, _, _ = strings.Cut(codeset, "@")
	if strings.EqualFold(strings.ReplaceAll(codeset, "-", ""), "utf8") {
		codeset = "UTF-8"
	}
	if data != "" && !strings.HasSuffix(data, "\n") {
		data += "\n"
	}
	return data + locale + " " + codeset + "\n", nil
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		switch c.Action {
		case resource.Forget:
			out = append(out, modules.Forgotten(c))
			continue
		case resource.Adopt:
			out = append(out, modules.OK(c, c.NewState))
			continue
		}
		want := c.Desired.Data.(string)
		lv := liveOf(c.Live)
		if err := m.apply(ctx, rt, c.Addr.ID, want, lv); err != nil {
			// A setting can change part-way (hostname set, /etc/hosts not), so keep the value from before msw.
			out = append(out, resource.Result{Addr: c.Addr, Err: err, State: resource.Attrs{"previous": previous(c.State, lv.Value)}})
			continue
		}
		out = append(out, modules.OK(c, record(c.State, lv.Value, want)))
	}
	return out
}

func sudo(argv ...string) runner.Cmd { return runner.Cmd{Argv: argv, Sudo: true, Mutates: true} }

func (m *Mod) apply(ctx context.Context, rt *modules.Runtime, id, want string, lv *live) error {
	run := func(argv ...string) error {
		_, err := rt.Cmd(ctx, sudo(argv...))
		return err
	}
	switch id {
	case Hostname:
		if lv.Value != want {
			if err := run("hostnamectl", "set-hostname", want); err != nil {
				return err
			}
		}
		if lv.HostsCheck {
			if h := rewriteHosts(lv.Hosts, want); h != lv.Hosts {
				return m.install(ctx, rt, "/etc/hosts", h)
			}
		}
	case Timezone:
		return run("timedatectl", "set-timezone", want)
	case Locale:
		if !lv.LocaleCheck {
			return run("localectl", "set-locale", "LANG="+want)
		}
		gen, regen, err := localeGen(lv, want)
		if err != nil {
			return err
		}
		if gen != lv.LocaleGen {
			if err := m.install(ctx, rt, "/etc/locale.gen", gen); err != nil {
				return err
			}
		}
		if regen {
			if err := run("locale-gen"); err != nil {
				return err
			}
		}
		if lv.Value != want {
			return run("update-locale", "LANG="+want)
		}
	case Keymap:
		return run("localectl", "set-x11-keymap", want)
	default:
		return errors.New("unknown system setting " + id)
	}
	return nil
}

// install replaces a root-owned file through a private temp file.
func (m *Mod) install(ctx context.Context, rt *modules.Runtime, dest, data string) error {
	dir, err := os.MkdirTemp("", "msw-system-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir) //nolint:errcheck
	tmp := filepath.Join(dir, filepath.Base(dest))
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		return err
	}
	_, err = rt.Cmd(ctx, sudo("install", "-m", "0644", tmp, dest))
	return err
}
