package repos

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"msw/internal/keys"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/spec"
)

func aptSourcePath(name string) string  { return "/etc/apt/sources.list.d/msw-" + name + ".sources" }
func aptKeyringPath(name string) string { return "/etc/apt/keyrings/msw-" + name + ".gpg" }
func aptAuthPath(name string) string    { return "/etc/apt/auth.conf.d/msw-" + name + ".conf" }

type aptWant struct {
	name string
	repo spec.AptRepo
	// Filled by Plan.
	source, keyring, auth *managed
	fingerprint           string
}

func (w *aptWant) files() []*managed {
	var out []*managed
	for _, f := range []*managed{w.keyring, w.auth, w.source} {
		if f != nil {
			out = append(out, f)
		}
	}
	return out
}

type aptLive struct {
	source, keyring, auth liveFile
}

func aptDesired(rt *modules.Runtime, name string, r spec.AptRepo) (*resource.Desired, error) {
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("repos.apt: %q is not a valid repo name", name)
	}
	reqs, err := parseRequires(r.Requires)
	if err != nil {
		return nil, fmt.Errorf("repos.apt.%s: %w", name, err)
	}
	d := &resource.Desired{
		Addr:     resource.Addr(Apt, name),
		Data:     &aptWant{name: name, repo: r},
		Pos:      r.Pos,
		Requires: reqs,
		Attrs:    resource.Attrs{"file": aptSourcePath(name)},
	}
	if r.Key != "" || r.KeyURL != "" {
		d.Attrs["keyring"] = aptKeyringPath(name)
	}
	if r.Auth != nil {
		d.Sensitive = true
		d.Unknown = rt.Spec != nil && rt.Spec.HasUnknown("repos", "apt", name, "auth")
		addSensitive(rt, r.Auth)
	}
	return d, nil
}

func (m *Mod) observeApt(name string) (*resource.Live, error) {
	var lv aptLive
	var err error
	if lv.source, err = m.read(aptSourcePath(name)); err != nil {
		return nil, err
	}
	if lv.keyring, err = m.read(aptKeyringPath(name)); err != nil {
		return nil, err
	}
	if lv.auth, err = m.read(aptAuthPath(name)); err != nil {
		return nil, err
	}
	return &resource.Live{Exists: lv.source.exists || lv.keyring.exists || lv.auth.exists, Data: &lv}, nil
}

func liveApt(l *resource.Live) *aptLive {
	if l != nil {
		if lv, ok := l.Data.(*aptLive); ok {
			return lv
		}
	}
	return &aptLive{}
}

func (lv *aptLive) file(p, name string) liveFile {
	switch p {
	case aptSourcePath(name):
		return lv.source
	case aptKeyringPath(name):
		return lv.keyring
	case aptAuthPath(name):
		return lv.auth
	}
	return liveFile{}
}

func (m *Mod) planApt(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	lv := liveApt(it.Live)
	if it.Desired == nil {
		c := modules.ThreeWay(it, true, nil)
		if c.Action == resource.Delete {
			c.Detail = strings.Join(aptParts(lv.keyring.exists, lv.auth.exists), " + ")
		}
		return c, nil
	}
	w := it.Desired.Data.(*aptWant)
	if err := m.resolveApt(ctx, rt, w, lv); err != nil {
		return nil, err
	}
	var changed []string
	var diff []resource.AttrDiff
	for _, f := range w.files() {
		lf := lv.file(f.path, w.name)
		if m.matches(rt, f, lf, it.State.String(f.stateKey)) {
			continue
		}
		part := aptPart(f.path, w.name)
		changed = append(changed, part)
		diff = append(diff, fileDiff(part, f, lf))
	}
	if w.keyring == nil && lv.keyring.exists {
		changed = append(changed, "keyring")
		diff = append(diff, resource.AttrDiff{Name: "keyring", Old: "present", New: "absent"})
	}
	if w.auth == nil && lv.auth.exists {
		changed = append(changed, "auth")
		diff = append(diff, resource.AttrDiff{Name: "auth", Old: "present", New: "absent", Sensitive: true})
	}
	c := modules.ThreeWay(it, len(changed) == 0, diff)
	switch c.Action {
	case resource.Create:
		c.Detail = strings.Join(aptParts(w.keyring != nil, w.auth != nil), " + ")
	case resource.Recreate:
		c.Detail = c.Reason
	case resource.Update:
		c.Detail = strings.Join(changed, ", ") + " changed"
		if it.InState && lv.source.readable && sha256Hex(lv.source.content) != it.State.String("sha256") {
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

func aptParts(keyring, auth bool) []string {
	parts := []string{"deb822 source"}
	if keyring {
		parts = append(parts, "keyring")
	}
	if auth {
		parts = append(parts, "auth")
	}
	return parts
}

func aptPart(p, name string) string {
	switch p {
	case aptKeyringPath(name):
		return "keyring"
	case aptAuthPath(name):
		return "auth"
	}
	return "source"
}

func fileDiff(name string, f *managed, lf liveFile) resource.AttrDiff {
	d := resource.AttrDiff{Name: name, Sensitive: f.sensitive, Old: "absent", New: "present"}
	if f.sensitive {
		if lf.exists {
			d.Old = "(sensitive)"
		}
		d.New = "(sensitive)"
		return d
	}
	d.New = "sha256:" + sha256Hex(f.content)[:12]
	switch {
	case lf.readable:
		d.Old = "sha256:" + sha256Hex(lf.content)[:12]
	case lf.exists:
		d.Old = "unreadable"
	}
	if lf.exists && lf.mode != f.mode {
		d.Old += fmt.Sprintf(" mode %04o", lf.mode)
		d.New += fmt.Sprintf(" mode %04o", f.mode)
	}
	return d
}

func (m *Mod) resolveApt(ctx context.Context, rt *modules.Runtime, w *aptWant, lv *aptLive) error {
	r := w.repo
	signedBy := ""
	if r.Key != "" || r.KeyURL != "" {
		bin, fp, err := m.aptKey(ctx, rt, r, lv.keyring)
		if err != nil {
			return err
		}
		w.keyring = &managed{path: aptKeyringPath(w.name), mode: 0o644, content: bin}
		w.fingerprint = fp
		signedBy = aptKeyringPath(w.name)
	}
	var src []byte
	firstURI := ""
	if r.Source != "" {
		var err error
		if src, firstURI, err = inlineDeb822(r.Source, signedBy); err != nil {
			return err
		}
	} else {
		src = renderDeb822(r, signedBy)
		if f := strings.Fields(r.URIs); len(f) > 0 {
			firstURI = f[0]
		}
	}
	w.source = &managed{path: aptSourcePath(w.name), mode: 0o644, content: src, stateKey: "sha256"}
	if r.Auth != nil {
		content, err := aptAuth(firstURI, r.Auth)
		if err != nil {
			return err
		}
		w.auth = &managed{path: aptAuthPath(w.name), mode: 0o600, content: content, sensitive: true, stateKey: "auth_hmac"}
	}
	return nil
}

// aptKey returns the binary keyring and the fingerprint to record. When key_url cannot be
// fetched, a live keyring that still holds the pinned fingerprint is kept.
func (m *Mod) aptKey(ctx context.Context, rt *modules.Runtime, r spec.AptRepo, live liveFile) ([]byte, string, error) {
	data := []byte(r.Key)
	if r.Key == "" {
		var err error
		data, err = m.fetchKey(ctx, rt, r.KeyURL)
		if err != nil {
			if r.KeyFingerprint == "" || !live.readable {
				return nil, "", err
			}
			el, perr := keys.Parse(live.content)
			if perr != nil || keys.Verify(el, r.KeyFingerprint) != nil {
				return nil, "", err
			}
			rt.Notice("repos.apt: %v; kept the current keyring, which holds %s", err, normFP(r.KeyFingerprint))
			return live.content, normFP(r.KeyFingerprint), nil
		}
	}
	el, err := keys.Parse(data)
	if err != nil {
		return nil, "", fmt.Errorf("key: %w", err)
	}
	fp := strings.Join(keys.Fingerprints(el), " ")
	if r.KeyFingerprint != "" {
		if err := keys.Verify(el, r.KeyFingerprint); err != nil {
			return nil, "", err
		}
		fp = normFP(r.KeyFingerprint)
	}
	bin, err := keys.Dearmor(el)
	if err != nil {
		return nil, "", err
	}
	return bin, fp, nil
}

func normFP(fp string) string { return strings.ToUpper(strings.Join(strings.Fields(fp), "")) }

func renderDeb822(r spec.AptRepo, signedBy string) []byte {
	var b strings.Builder
	field := func(k, v string) {
		if v = strings.TrimSpace(v); v != "" {
			b.WriteString(k + ": " + v + "\n")
		}
	}
	types := r.Types
	if types == "" {
		types = "deb"
	}
	field("Types", types)
	field("URIs", r.URIs)
	field("Suites", r.Suites)
	field("Components", r.Components)
	field("Architectures", r.Architectures)
	field("Signed-By", signedBy)
	return []byte(b.String())
}

// inlineDeb822 keeps the source verbatim, adding Signed-By to stanzas without one.
// It also returns the first URI, for auth.
func inlineDeb822(src, signedBy string) ([]byte, string, error) {
	lines := strings.Split(strings.TrimRight(src, "\n"), "\n")
	var out []string
	firstURI := ""
	fields, signed := false, false
	flush := func() {
		if fields && !signed && signedBy != "" {
			out = append(out, "Signed-By: "+signedBy)
		}
		fields, signed = false, false
	}
	for _, l := range lines {
		t := strings.TrimSpace(l)
		switch {
		case t == "":
			flush()
		case strings.HasPrefix(t, "#"):
		case l[0] == ' ' || l[0] == '\t':
		default:
			if strings.HasPrefix(t, "deb ") || strings.HasPrefix(t, "deb-src ") {
				return nil, "", fmt.Errorf("inline source must use the deb822 format (Types:, URIs:, Suites:), not a one-line entry")
			}
			fields = true
			k, v, _ := strings.Cut(l, ":")
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "signed-by":
				signed = true
			case "uris":
				if f := strings.Fields(v); firstURI == "" && len(f) > 0 {
					firstURI = f[0]
				}
			}
		}
		out = append(out, l)
	}
	flush()
	return []byte(strings.Join(out, "\n") + "\n"), firstURI, nil
}

func aptAuth(uri string, a *spec.RepoAuth) ([]byte, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("auth needs an http(s) URI to take the host from, got %q", uri)
	}
	if strings.ContainsAny(a.Login, " \t\r\n") || strings.ContainsAny(a.Password, " \t\r\n") {
		return nil, fmt.Errorf("auth login and password must not contain whitespace")
	}
	line := "machine " + u.Host
	if a.Login != "" {
		line += " login " + a.Login
	}
	if a.Password != "" {
		line += " password " + a.Password
	}
	return []byte(line + "\n"), nil
}

func (w *aptWant) state(rt *modules.Runtime) resource.Attrs {
	st := resource.Attrs{"file": w.source.path, "sha256": sha256Hex(w.source.content)}
	if w.keyring != nil {
		st["keyring"] = w.keyring.path
		if w.fingerprint != "" {
			st["key_fingerprint"] = w.fingerprint
		}
	}
	if w.auth != nil {
		st["auth"] = w.auth.path
		if h, ok := hmacOf(rt, w.auth.content); ok {
			st["auth_hmac"] = h
		}
	}
	return st
}

func (m *Mod) applyApt(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	lv := liveApt(c.Live)
	name := c.Addr.ID
	if c.Action.IsRemoval() {
		var paths []string
		for _, f := range []struct {
			p  string
			lf liveFile
		}{{aptSourcePath(name), lv.source}, {aptKeyringPath(name), lv.keyring}, {aptAuthPath(name), lv.auth}} {
			if f.lf.exists {
				paths = append(paths, f.p)
			}
		}
		if err := m.remove(ctx, rt, paths...); err != nil {
			return failed(c, err)
		}
		rt.SetShared(SharedChanged, true)
		return resource.Result{Addr: c.Addr}
	}
	w := c.Desired.Data.(*aptWant)
	for _, f := range w.files() {
		if m.matches(rt, f, lv.file(f.path, name), c.State.String(f.stateKey)) {
			continue
		}
		if err := m.write(ctx, rt, f); err != nil {
			return failed(c, err)
		}
	}
	var stale []string
	if w.keyring == nil && lv.keyring.exists {
		stale = append(stale, aptKeyringPath(name))
	}
	if w.auth == nil && lv.auth.exists {
		stale = append(stale, aptAuthPath(name))
	}
	if err := m.remove(ctx, rt, stale...); err != nil {
		return failed(c, err)
	}
	rt.SetShared(SharedChanged, true)
	return modules.OK(c, w.state(rt))
}
