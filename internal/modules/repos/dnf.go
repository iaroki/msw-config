package repos

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"msw/internal/keys"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/spec"
)

func dnfRepoPath(name string) string { return "/etc/yum.repos.d/msw-" + name + ".repo" }

type dnfWant struct {
	name string
	repo spec.DnfRepo
	// Filled by Plan.
	id      string
	gpgkeys []string
	enabled bool
	file    *managed
}

func dnfDesired(rt *modules.Runtime, name string, r spec.DnfRepo) (*resource.Desired, error) {
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("repos.dnf: %q is not a valid repo name", name)
	}
	reqs, err := parseRequires(r.Requires)
	if err != nil {
		return nil, fmt.Errorf("repos.dnf.%s: %w", name, err)
	}
	d := &resource.Desired{
		Addr:     resource.Addr(Dnf, name),
		Data:     &dnfWant{name: name, repo: r},
		Pos:      r.Pos,
		Requires: reqs,
		Attrs:    resource.Attrs{"file": dnfRepoPath(name)},
	}
	if r.Auth != nil {
		d.Sensitive = true
		addSensitive(rt, r.Auth)
	}
	return d, nil
}

func (m *Mod) observeDnf(name string) (*resource.Live, error) {
	lf, err := m.read(dnfRepoPath(name))
	if err != nil {
		return nil, err
	}
	return &resource.Live{Exists: lf.exists, Data: lf}, nil
}

func liveFileOf(l *resource.Live) liveFile {
	if l != nil {
		if lf, ok := l.Data.(liveFile); ok {
			return lf
		}
	}
	return liveFile{}
}

func (m *Mod) planDnf(rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	lf := liveFileOf(it.Live)
	if it.Desired == nil {
		c := modules.ThreeWay(it, true, nil)
		if c.Action == resource.Delete {
			c.Detail = "repo file"
		}
		return c, nil
	}
	w := it.Desired.Data.(*dnfWant)
	if err := w.resolve(); err != nil {
		return nil, err
	}
	equal := m.matches(rt, w.file, lf, it.State.String(w.file.stateKey))
	var diff []resource.AttrDiff
	if !equal {
		diff = append(diff, fileDiff("repo file", w.file, lf))
	}
	c := modules.ThreeWay(it, equal, diff)
	switch c.Action {
	case resource.Create:
		c.Detail = "repo file"
		if w.repo.KeyFingerprint != "" {
			c.Detail += " + rpm key import"
		}
	case resource.Recreate:
		c.Detail = c.Reason
	case resource.Update:
		c.Detail = "repo file changed"
		if it.InState && !w.file.sensitive && lf.readable && sha256Hex(lf.content) != it.State.String("sha256") {
			c.Drift = true
		}
	case resource.Adopt:
		c.NewState = w.state(rt)
	case resource.Noop:
		if it.InState {
			c.NewState = w.state(rt)
		}
	}
	return c, nil
}

func (w *dnfWant) resolve() error {
	r := w.repo
	sensitive := r.Auth != nil
	var content string
	if r.Source != "" {
		lines := strings.Split(strings.TrimRight(r.Source, "\n"), "\n")
		secs := parseINI(lines)
		if len(secs) == 0 {
			return fmt.Errorf("inline source has no [repo] section")
		}
		first := secs[0]
		w.id = first.id
		w.gpgkeys = splitKeys(first.keys["gpgkey"])
		w.enabled = first.keys["enabled"] != "0"
		for _, s := range secs {
			if _, ok := s.keys["password"]; ok {
				sensitive = true
			}
		}
		if r.Auth != nil {
			ins, err := authLines(r.Auth)
			if err != nil {
				return err
			}
			at := first.end
			for at > first.start+1 && strings.TrimSpace(lines[at-1]) == "" {
				at--
			}
			lines = append(lines[:at], append(ins, lines[at:]...)...)
		}
		content = strings.Join(lines, "\n") + "\n"
	} else {
		w.id = w.name
		w.gpgkeys = splitKeys(r.Gpgkey)
		w.enabled = r.Enabled == nil || *r.Enabled
		var err error
		if content, err = renderRepo(w.name, r); err != nil {
			return err
		}
	}
	if !idRe.MatchString(w.id) {
		return fmt.Errorf("%q is not a valid repo id", w.id)
	}
	if r.KeyFingerprint != "" && len(w.gpgkeys) == 0 {
		return fmt.Errorf("key_fingerprint needs gpgkey")
	}
	w.file = &managed{path: dnfRepoPath(w.name), mode: 0o644, content: []byte(content), stateKey: "sha256"}
	if sensitive {
		w.file.mode, w.file.sensitive, w.file.stateKey = 0o600, true, "hmac"
	}
	return nil
}

func renderRepo(id string, r spec.DnfRepo) (string, error) {
	var b strings.Builder
	var bad []string
	kv := func(k, v string) {
		if v == "" {
			return
		}
		if strings.ContainsAny(v, "\r\n") {
			bad = append(bad, k)
			return
		}
		b.WriteString(k + "=" + v + "\n")
	}
	b.WriteString("[" + id + "]\n")
	name := r.Name
	if name == "" {
		name = id
	}
	kv("name", name)
	kv("baseurl", r.Baseurl)
	kv("metalink", r.Metalink)
	kv("mirrorlist", r.Mirrorlist)
	kv("enabled", boolDigit(r.Enabled == nil || *r.Enabled))
	switch {
	case r.Gpgcheck != nil:
		kv("gpgcheck", boolDigit(*r.Gpgcheck))
	case r.Gpgkey != "":
		kv("gpgcheck", "1")
	}
	kv("gpgkey", r.Gpgkey)
	if len(bad) > 0 {
		return "", fmt.Errorf("%s must be a single line", strings.Join(bad, ", "))
	}
	if r.Auth != nil {
		ins, err := authLines(r.Auth)
		if err != nil {
			return "", err
		}
		b.WriteString(strings.Join(ins, "\n") + "\n")
	}
	return b.String(), nil
}

func authLines(a *spec.RepoAuth) ([]string, error) {
	if strings.ContainsAny(a.Login, "\r\n") || strings.ContainsAny(a.Password, "\r\n") {
		return nil, fmt.Errorf("auth login and password must be a single line")
	}
	var out []string
	if a.Login != "" {
		out = append(out, "username="+a.Login)
	}
	if a.Password != "" {
		out = append(out, "password="+a.Password)
	}
	return out, nil
}

func boolDigit(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func splitKeys(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
}

type iniSection struct {
	id         string
	keys       map[string]string
	start, end int
}

// parseINI reads dnf repo sections; indented lines continue the previous value.
func parseINI(lines []string) []iniSection {
	var secs []iniSection
	last := ""
	for i, l := range lines {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]"):
			if n := len(secs); n > 0 {
				secs[n-1].end = i
			}
			secs = append(secs, iniSection{id: strings.TrimSpace(t[1 : len(t)-1]), keys: map[string]string{}, start: i, end: len(lines)})
			last = ""
		case t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") || len(secs) == 0:
		case (l[0] == ' ' || l[0] == '\t') && last != "":
			secs[len(secs)-1].keys[last] += " " + t
		default:
			k, v, ok := strings.Cut(t, "=")
			if !ok {
				continue
			}
			last = strings.ToLower(strings.TrimSpace(k))
			secs[len(secs)-1].keys[last] = strings.TrimSpace(v)
		}
	}
	return secs
}

func (w *dnfWant) state(rt *modules.Runtime) resource.Attrs {
	st := resource.Attrs{"file": w.file.path, "id": w.id}
	if d, ok := w.file.digest(rt); ok {
		st[w.file.stateKey] = d
	}
	if w.repo.KeyFingerprint != "" {
		st["key_fingerprint"] = normFP(w.repo.KeyFingerprint)
	}
	return st
}

func dnfBin(rt *modules.Runtime) string {
	if isDnf(rt.Facts.SystemPM) {
		return rt.Facts.SystemPM
	}
	return "dnf"
}

func (m *Mod) applyDnf(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	if c.Action.IsRemoval() {
		if err := m.remove(ctx, rt, dnfRepoPath(c.Addr.ID)); err != nil {
			return failed(c, err)
		}
		rt.SetShared(SharedChanged, true)
		return resource.Result{Addr: c.Addr}
	}
	w := c.Desired.Data.(*dnfWant)
	if w.repo.KeyFingerprint != "" {
		if err := m.rpmImport(ctx, rt, w); err != nil {
			return failed(c, err)
		}
	}
	if err := m.write(ctx, rt, w.file); err != nil {
		return failed(c, err)
	}
	rt.SetShared(SharedChanged, true)
	if w.enabled {
		if _, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{dnfBin(rt), "makecache", "--repo", w.id}, Sudo: true, Mutates: true}); err != nil {
			return failed(c, err)
		}
	}
	return modules.OK(c, w.state(rt))
}

// rpmImport verifies the repo's gpgkey against the pinned fingerprint and imports it, so dnf never prompts.
func (m *Mod) rpmImport(ctx context.Context, rt *modules.Runtime, w *dnfWant) error {
	var all []byte
	for _, u := range w.gpgkeys {
		data, err := m.loadKey(ctx, rt, u)
		if err != nil {
			return err
		}
		el, err := keys.Parse(data)
		if err != nil {
			return fmt.Errorf("gpgkey %s: %w", u, err)
		}
		a, err := keys.Armor(el)
		if err != nil {
			return err
		}
		all = append(all, a...)
	}
	el, err := keys.Parse(all)
	if err != nil {
		return err
	}
	if err := keys.Verify(el, w.repo.KeyFingerprint); err != nil {
		return err
	}
	armored, err := keys.Armor(el)
	if err != nil {
		return err
	}
	tmp, cleanup, err := tempFile("msw-"+w.name+".asc", armored)
	if err != nil {
		return err
	}
	defer cleanup()
	_, err = rt.Cmd(ctx, runner.Cmd{Argv: []string{"rpm", "--import", tmp}, Sudo: true, Mutates: true})
	return err
}

func (m *Mod) loadKey(ctx context.Context, rt *modules.Runtime, u string) ([]byte, error) {
	if strings.Contains(u, "$") {
		return nil, fmt.Errorf("gpgkey %s uses dnf variables and cannot be verified; use a literal URL", u)
	}
	if p, ok := strings.CutPrefix(u, "file://"); ok {
		return os.ReadFile(m.path(p))
	}
	return m.fetchKey(ctx, rt, u)
}

func coprGlob(id string) string {
	owner, project, _ := strings.Cut(id, "/")
	if g, ok := strings.CutPrefix(owner, "@"); ok {
		owner = "group_" + g
	}
	return "/etc/yum.repos.d/_copr:*:" + owner + ":" + project + ".repo"
}

func (m *Mod) observeCopr(id string) (*resource.Live, error) {
	found, err := filepath.Glob(m.path(coprGlob(id)))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return &resource.Live{}, nil
	}
	enabled := true
	if data, err := os.ReadFile(found[0]); err == nil {
		if secs := parseINI(strings.Split(string(data), "\n")); len(secs) > 0 {
			enabled = secs[0].keys["enabled"] != "0"
		}
	}
	return &resource.Live{Exists: true, Attrs: resource.Attrs{"enabled": enabled}, Data: enabled}, nil
}

func (m *Mod) planCopr(it *modules.PlanItem) (*resource.Change, error) {
	if it.Desired == nil {
		c := modules.ThreeWay(it, true, nil)
		if c.Action == resource.Delete {
			c.Detail = "dnf copr remove"
		}
		return c, nil
	}
	enabled, _ := it.Live.Data.(bool)
	c := modules.ThreeWay(it, enabled, nil)
	switch c.Action {
	case resource.Create:
		c.Detail = "dnf copr enable"
	case resource.Recreate:
		c.Detail = c.Reason
	case resource.Update:
		c.Detail = "copr repo is disabled"
		c.Diff = []resource.AttrDiff{{Name: "enabled", Old: "false", New: "true"}}
	case resource.Adopt:
		c.NewState = resource.Attrs{"enabled": true}
	case resource.Noop:
		if it.InState {
			c.NewState = resource.Attrs{"enabled": true}
		}
	}
	return c, nil
}

func (m *Mod) applyCopr(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	verb := "enable"
	if c.Action.IsRemoval() {
		verb = "remove"
	}
	if _, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{dnfBin(rt), "copr", verb, "-y", c.Addr.ID}, Sudo: true, Mutates: true}); err != nil {
		return failed(c, err)
	}
	rt.SetShared(SharedChanged, true)
	if c.Action.IsRemoval() {
		return resource.Result{Addr: c.Addr}
	}
	return modules.OK(c, resource.Attrs{"enabled": true})
}

func (m *Mod) observeEnable(ctx context.Context, rt *modules.Runtime, id string) (*resource.Live, error) {
	if !isDnf(rt.Facts.SystemPM) {
		return &resource.Live{}, nil
	}
	if m.enabled == nil {
		out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{dnfBin(rt), "repolist", "--enabled", "-q"}})
		if err != nil {
			return nil, err
		}
		m.enabled = parseRepolist(out.Stdout)
	}
	on := m.enabled[id]
	return &resource.Live{Exists: on, Attrs: resource.Attrs{"enabled": on}}, nil
}

// parseRepolist returns the repo ids in the first column, skipping the header.
func parseRepolist(out []byte) map[string]bool {
	ids := map[string]bool{}
	for l := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || (f[0] == "repo" && len(f) > 1 && f[1] == "id") {
			continue
		}
		ids[strings.TrimLeft(f[0], "*!")] = true
	}
	return ids
}

func (m *Mod) planEnable(rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	c := modules.ThreeWay(it, true, nil)
	if it.Desired == nil {
		if c.Action == resource.Delete {
			if it.State.Bool("previous") {
				c.Action, c.Label, c.StateOnly = resource.Forget, "forget", true
				c.Detail = "was enabled before msw; stays enabled"
			} else {
				c.Label, c.Detail = "disable", "restore previous: disabled"
			}
		}
		return c, nil
	}
	switch c.Action {
	case resource.Create:
		c.Label, c.Detail = "enable", enableCmd(rt, it.Addr.ID, true)
	case resource.Recreate:
		c.Label = "enable"
		c.Detail = "drift: disabled on system"
	case resource.Adopt:
		c.Detail = "already enabled"
		c.NewState = resource.Attrs{"enabled": true, "previous": true}
	case resource.Noop:
		if it.InState {
			c.NewState = resource.Attrs{"enabled": true, "previous": it.State.Bool("previous")}
		}
	}
	return c, nil
}

func enableArgv(rt *modules.Runtime, id string, on bool) []string {
	bin := dnfBin(rt)
	if bin == "dnf5" {
		return []string{bin, "config-manager", "setopt", id + ".enabled=" + boolDigit(on)}
	}
	flag := "--set-disabled"
	if on {
		flag = "--set-enabled"
	}
	return []string{bin, "config-manager", flag, id}
}

func enableCmd(rt *modules.Runtime, id string, on bool) string {
	return strings.Join(enableArgv(rt, id, on), " ")
}

func (m *Mod) applyEnable(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	on := !c.Action.IsRemoval()
	if _, err := rt.Cmd(ctx, runner.Cmd{Argv: enableArgv(rt, c.Addr.ID, on), Sudo: true, Mutates: true}); err != nil {
		return failed(c, err)
	}
	rt.SetShared(SharedChanged, true)
	if c.Action.IsRemoval() {
		return resource.Result{Addr: c.Addr}
	}
	return modules.OK(c, resource.Attrs{"enabled": true, "previous": c.State.Bool("previous")})
}
