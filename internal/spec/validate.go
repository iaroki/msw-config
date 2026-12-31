package spec

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"msw/internal/facts"
	"msw/internal/ytree"
)

type Level int

const (
	Warning Level = iota
	Error
)

type Issue struct {
	Level Level
	Pos   ytree.Pos
	Msg   string
}

func (i Issue) String() string {
	lv := "warning"
	if i.Level == Error {
		lv = "error"
	}
	if p := i.Pos.String(); p != "" {
		return fmt.Sprintf("%s: %s: %s", lv, p, i.Msg)
	}
	return lv + ": " + i.Msg
}

type Issues []Issue

func (is Issues) HasErrors() bool {
	return slices.ContainsFunc(is, func(i Issue) bool { return i.Level == Error })
}

func (is Issues) Err() error {
	var msgs []string
	for _, i := range is {
		if i.Level == Error {
			msgs = append(msgs, i.String())
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	return fmt.Errorf("spec is invalid:\n  %s", strings.Join(msgs, "\n  "))
}

var (
	addrRe     = regexp.MustCompile(`^[a-z][a-z.]*:.+$`)
	selectorRe = regexp.MustCompile(`^[a-z][a-z.]*(:.+)?$`)
	modeRe     = regexp.MustCompile(`^0?[0-7]{3,4}$`)

	fingerprintRe = regexp.MustCompile(`^(?:[0-9A-Fa-f]{40}|[0-9A-Fa-f]{64})$`)
)

// secretFields hold secrets by design; they stay sensitive even in a SOPS file encrypted as a whole.
var secretFields = [][]string{
	{"secrets", "*"},
	{"repos", "apt", "*", "auth", "*"},
	{"repos", "dnf", "*", "auth", "*"},
	{"files", "*", "*", "content"},
}

// sensitiveAllowed lists the only fields that may hold sensitive values; they never reach argv.
var sensitiveAllowed = append([][]string{
	{"vars", "*"},
	{"secrets", "*", "*"},
	{"scripts", "*", "env", "*"},
	{"edits", "*", "lines", "*"},
	{"edits", "*", "lines", "*", "line"},
	{"edits", "*", "blocks", "*"},
}, secretFields...)

// sensitivePrefixes are subtrees whose values may all be sensitive.
var sensitivePrefixes = [][]string{{"edits", "*", "set"}}

func underAny(p []string, prefixes [][]string) bool {
	return slices.ContainsFunc(prefixes, func(pre []string) bool { return len(p) > len(pre) && pathIs(p[:len(pre)], pre...) })
}

var plaintextKeyRe = regexp.MustCompile(`(?i)(password|token|secret)`)

// Validate checks a loaded spec beyond what decoding enforces.
func Validate(s *Spec, f facts.Facts) Issues {
	var is Issues
	add := func(lv Level, pos ytree.Pos, format string, args ...any) {
		is = append(is, Issue{Level: lv, Pos: pos, Msg: fmt.Sprintf(format, args...)})
	}
	// at is the position of a map key or list item in the merged tree.
	at := func(path ...string) ytree.Pos {
		parent, last := s.Tree.Lookup(path[:len(path)-1]...), path[len(path)-1]
		if e := parent.Entry(last); e != nil {
			return e.KeyPos
		}
		if n := parent.Lookup(last); n != nil {
			return n.Pos
		}
		return ytree.Pos{}
	}
	for _, w := range s.Warnings {
		add(Warning, ytree.Pos{}, "%s", w)
	}

	type section struct {
		mgr string
		sec *PkgSection
	}
	var sections []section
	if s.Packages.Brew != nil {
		sections = append(sections, section{"brew", &s.Packages.Brew.PkgSection})
	}
	if s.Packages.Flatpak != nil {
		sections = append(sections, section{"flatpak", &s.Packages.Flatpak.PkgSection})
	}
	if s.Packages.System != nil {
		sections = append(sections, section{"system", s.Packages.System})
	}
	aptActive, dnfActive := f.SystemPM == "apt", strings.HasPrefix(f.SystemPM, "dnf")
	owner := map[string]string{}
	for _, sc := range sections {
		mgr, sec := sc.mgr, sc.sec
		for _, r := range sec.Remove {
			if strings.HasPrefix(r, "-") {
				add(Error, at("packages", mgr, "remove"), "packages.%s: %q is not a package name", mgr, r)
			}
		}
		for _, it := range sec.Install {
			if strings.HasPrefix(it.Name, "-") {
				add(Error, it.Pos, "packages.%s: %q is not a package name", mgr, it.Name)
			}
			for _, r := range sec.Remove {
				if ok, _ := path.Match(r, it.Name); ok {
					add(Error, it.Pos, "packages.%s: %q is in both install and remove", mgr, it.Name)
				}
			}
			if prev, ok := owner[it.Name]; ok && prev != mgr {
				add(Warning, it.Pos, "%q is installed by both packages.%s and packages.%s", it.Name, prev, mgr)
			} else {
				owner[it.Name] = mgr
			}
			if opts := it.DnfOnly(); len(opts) > 0 && mgr != "system" {
				add(Error, it.Pos, "packages.%s: %s: %s is only supported in packages.system on dnf", mgr, it.Name, strings.Join(opts, ", "))
			}
			switch mgr {
			case "brew":
				if it.Version != "" {
					add(Error, it.Pos, "packages.brew: %s: version pinning is not supported by brew; use a versioned formula such as %s@<major>", it.Name, it.Name)
				}
				if it.Kind != "" && it.Kind != "formula" && it.Kind != "cask" {
					add(Error, it.Pos, "packages.brew: %s: kind must be formula or cask", it.Name)
				}
			case "flatpak":
				if it.Version != "" {
					add(Error, it.Pos, "packages.flatpak: %s: version is not supported; use branch (and optionally commit)", it.Name)
				}
			case "system":
				if it.Source != "" && !strings.HasPrefix(it.Source, "https://") {
					add(Error, it.Pos, "packages.system: %s: source must be an https URL", it.Name)
				}
				if opts := it.DnfOnly(); len(opts) > 0 && aptActive {
					add(Error, it.Pos, "packages.system: %s: %s is dnf-only; skip the item on apt with when:", it.Name, strings.Join(opts, ", "))
				}
				checkItemOptions(it, add)
				if it.Repo != "" {
					_, apt := s.Repos.Apt[it.Repo]
					_, dnf := s.Repos.Dnf[it.Repo]
					switch {
					case aptActive && !apt:
						add(Error, it.Pos, "packages.system: %s: repo %q is not declared in repos.apt", it.Name, it.Repo)
					case dnfActive && !dnf:
						add(Error, it.Pos, "packages.system: %s: repo %q is not declared in repos.dnf", it.Name, it.Repo)
					}
				}
			}
			checkRequires(it.Requires, it.Pos, add)
		}
	}
	if s.Packages.System != nil {
		checkReplaces(s.Packages.System.Install, add)
	}
	if fp := s.Packages.Flatpak; fp != nil && fp.Scope != "" && fp.Scope != "system" && fp.Scope != "user" {
		add(Error, at("packages", "flatpak", "scope"), "packages.flatpak.scope must be \"system\" or \"user\"")
	}

	// Only the active backend's repos must be complete: facts the other backend uses, such as codename, are empty here.
	for _, name := range slices.Sorted(maps.Keys(s.Repos.Apt)) {
		r := s.Repos.Apt[name]
		if aptActive && r.Source == "" && (r.URIs == "" || r.Suites == "") {
			add(Error, r.Pos, "repos.apt.%s: set uris and suites, or an inline source", name)
		}
		if (r.KeyURL != "" || r.Key != "") && r.KeyFingerprint == "" {
			add(Warning, r.Pos, "repos.apt.%s: key_fingerprint is missing; the key is not verified", name)
		}
		if r.KeyURL != "" && !strings.HasPrefix(r.KeyURL, "https://") {
			add(Error, r.Pos, "repos.apt.%s: key_url must use https", name)
		}
		checkRequires(r.Requires, r.Pos, add)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Repos.Dnf)) {
		r := s.Repos.Dnf[name]
		if dnfActive && r.Source == "" && r.Baseurl == "" && r.Metalink == "" && r.Mirrorlist == "" {
			add(Error, r.Pos, "repos.dnf.%s: set baseurl, metalink or mirrorlist, or an inline source", name)
		}
		if r.Gpgkey != "" && r.KeyFingerprint == "" {
			add(Warning, r.Pos, "repos.dnf.%s: key_fingerprint is missing; the key is not verified", name)
		}
		checkRequires(r.Requires, r.Pos, add)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Repos.Release)) {
		r := s.Repos.Release[name]
		if dnfActive && (r.Package == "" || r.URL == "") {
			add(Error, r.Pos, "repos.release.%s: set package and url", name)
		}
		if r.URL != "" && !strings.HasPrefix(r.URL, "https://") {
			add(Error, r.Pos, "repos.release.%s: url must use https", name)
		}
		if r.KeyURL != "" && !strings.HasPrefix(r.KeyURL, "https://") {
			add(Error, r.Pos, "repos.release.%s: key_url must use https", name)
		}
		switch fp := strings.Join(strings.Fields(r.KeyFingerprint), ""); {
		case fp == "":
			add(Error, r.Pos, "repos.release.%s: key_fingerprint is required; msw checks the package signature against it", name)
		case !fingerprintRe.MatchString(fp):
			add(Error, r.Pos, "repos.release.%s: key_fingerprint must be 40 or 64 hex digits", name)
		}
		if sec := s.Packages.System; dnfActive && sec != nil && r.Package != "" {
			for _, it := range sec.Install {
				if it.Name == r.Package {
					add(Error, it.Pos, "packages.system: %s is managed by repos.release.%s; remove it from install", it.Name, name)
				}
			}
		}
		checkRequires(r.Requires, r.Pos, add)
	}
	for i, c := range s.Repos.Copr {
		if strings.Count(c, "/") != 1 {
			add(Error, at("repos", "copr", strconv.Itoa(i)), "repos.copr: %q must be owner/project", c)
		}
	}

	seenUsers := map[string]bool{}
	for _, u := range s.Users {
		switch {
		case u.Name == "":
			add(Error, u.Pos, "users: an entry has no name")
		case seenUsers[u.Name]:
			add(Error, u.Pos, "users: %s is listed twice", u.Name)
		}
		seenUsers[u.Name] = true
		if u.Shell != "" && !strings.HasPrefix(u.Shell, "/") {
			add(Error, u.Pos, "users.%s.shell must be an absolute path", u.Name)
		}
		for _, g := range u.Groups {
			checkRequires(g.Requires, g.Pos, add)
		}
		checkRequires(u.Requires, u.Pos, add)
	}

	dests := map[string]string{}
	for _, scope := range []struct {
		name string
		m    map[string]FileEntry
	}{{"user", s.Files.User}, {"system", s.Files.System}} {
		for _, src := range slices.Sorted(maps.Keys(scope.m)) {
			e := scope.m[src]
			switch e.Method {
			case "", "copy", "symlink", "template":
			default:
				add(Error, e.Pos, "files.%s.%s: method must be copy, symlink or template", scope.name, src)
			}
			if e.Mode != "" && !modeRe.MatchString(e.Mode) {
				add(Error, e.Pos, "files.%s.%s: mode %q is not an octal file mode", scope.name, src, e.Mode)
			}
			if e.Decrypt != "" && e.Decrypt != "sops" && e.Decrypt != "none" {
				add(Error, e.Pos, "files.%s.%s: decrypt must be \"sops\" or \"none\"", scope.name, src)
			}
			if scope.name == "system" && !strings.HasPrefix(e.Dest, "/") {
				add(Error, e.Pos, "files.system.%s: dest must be an absolute path", src)
			}
			if scope.name == "user" && !strings.HasPrefix(e.Dest, "~/") && !strings.HasPrefix(e.Dest, "/") {
				add(Error, e.Pos, "files.user.%s: dest must start with ~/ or /", src)
			}
			if scope.name == "system" && e.Method == "symlink" {
				add(Error, e.Pos, "files.system.%s: symlink is only supported in user scope", src)
			}
			if prev, ok := dests[e.Dest]; ok {
				add(Error, e.Pos, "files: %s is the dest of both %s and %s", e.Dest, prev, src)
			}
			dests[e.Dest] = src
			if e.Content == "" && (e.Src.Remote == nil || e.Src.Remote.Commit != "") && !exists(e.Src.Path) {
				add(Error, e.Pos, "files.%s: source %s does not exist", scope.name, src)
			}
			checkRequires(e.Requires, e.Pos, add)
		}
	}

	for _, unit := range slices.Sorted(maps.Keys(s.Services)) {
		svc := s.Services[unit]
		if svc.Scope != "" && svc.Scope != "system" && svc.Scope != "user" {
			add(Error, svc.Pos, "services.%s.scope must be \"system\" or \"user\"", unit)
		}
		if svc.Enabled == nil && svc.Running == nil {
			add(Warning, svc.Pos, "services.%s sets neither enabled nor running", unit)
		}
		checkRequires(svc.Requires, svc.Pos, add)
	}

	for _, dir := range slices.Sorted(maps.Keys(s.Dconf)) {
		if !strings.HasPrefix(dir, "/") || strings.HasSuffix(dir, "/") {
			add(Error, at("dconf", dir), "dconf: %q must be an absolute dir without a trailing slash", dir)
		}
		keys := s.Dconf[dir]
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			if err := checkDconfValue(keys[k]); err != nil {
				add(Error, keys[k].Pos, "dconf %s/%s: %v", dir, k, err)
			}
		}
	}

	for _, sel := range slices.Sorted(maps.Keys(s.Requires)) {
		pos := at("requires", sel)
		if !selectorRe.MatchString(sel) {
			add(Error, pos, "requires: %q is not a selector (module, module:id or module:glob)", sel)
		}
		checkRequires(s.Requires[sel], pos, add)
	}

	validateExtensions(s, dests, add)
	checkSensitive(s.Tree, add)
	return is
}

// CheckEncrypted reports each plaintext secrets: value as an error, for secrets.require_encrypted.
func CheckEncrypted(s *Spec) Issues {
	var is Issues
	for _, name := range s.PlaintextSecrets {
		var pos ytree.Pos
		if n := s.Tree.Lookup("secrets", name); n != nil {
			pos = n.Pos
		}
		is = append(is, Issue{Level: Error, Pos: pos, Msg: fmt.Sprintf("secrets.%s is plaintext; encrypt it with \"msw secret encrypt\" or set secrets.require_encrypted: false", name)})
	}
	return is
}

// checkItemOptions checks the dnf transaction options of one packages.system item.
func checkItemOptions(it PkgItem, add func(Level, ytree.Pos, string, ...any)) {
	if len(it.Replaces) > 0 && strings.HasPrefix(it.Name, "@") {
		add(Error, it.Pos, "packages.system: %s: replaces is not supported on a group", it.Name)
	}
	for _, r := range it.Replaces {
		switch ok, err := path.Match(r, it.Name); {
		case r == "" || strings.HasPrefix(r, "-") || err != nil:
			add(Error, it.Pos, "packages.system: %s: replaces entry %q is not a package name or glob", it.Name, r)
		case ok:
			add(Error, it.Pos, "packages.system: %s: replaces entry %q matches the package itself", it.Name, r)
		}
	}
	for _, x := range it.ExcludePackages {
		if x == "" || strings.HasPrefix(x, "-") {
			add(Error, it.Pos, "packages.system: %s: exclude_packages entry %q is not a package name or glob", it.Name, x)
		}
	}
}

// replacedBy reports whether a replaces list matches name.
func replacedBy(replaces []string, name string) bool {
	for _, r := range replaces {
		if ok, _ := path.Match(r, name); ok {
			return true
		}
	}
	return false
}

// checkReplaces reports install items that another item replaces, and items that replace each other.
func checkReplaces(items []PkgItem, add func(Level, ytree.Pos, string, ...any)) {
	for i, a := range items {
		for j, b := range items {
			if i == j || !replacedBy(a.Replaces, b.Name) {
				continue
			}
			switch {
			case !replacedBy(b.Replaces, a.Name):
				add(Error, b.Pos, "packages.system: %s is in install and also replaced by %s", b.Name, a.Name)
			case i < j:
				add(Error, a.Pos, "packages.system: circular replacement: %s and %s replace each other", a.Name, b.Name)
			}
		}
	}
}

func checkRequires(reqs []string, pos ytree.Pos, add func(Level, ytree.Pos, string, ...any)) {
	for _, r := range reqs {
		if !addrRe.MatchString(r) {
			add(Error, pos, "requires: %q is not an address (module:id)", r)
		}
	}
}

// CheckDconfValue reports whether v is a dconf value the spec accepts.
func CheckDconfValue(v *ytree.Node) error { return checkDconfValue(v) }

func checkDconfValue(v *ytree.Node) error {
	switch {
	case v.IsNull():
		return fmt.Errorf("value is empty")
	case v.IsSeq():
		for _, it := range v.Items {
			if !it.IsScalar() {
				return fmt.Errorf("lists may only hold scalars; use a map with only gvariant: \"...\" for complex values")
			}
		}
	case v.IsMap():
		if len(v.Entries) != 1 || v.Entries[0].Key != "gvariant" || !v.Entries[0].Value.IsString() {
			return fmt.Errorf("maps must hold only gvariant: \"...\"")
		}
	}
	return nil
}

func checkSensitive(t *ytree.Node, add func(Level, ytree.Pos, string, ...any)) {
	t.Walk(func(p []string, n *ytree.Node) bool {
		if n.Sensitive && n.IsScalar() && !matchesAny(p, sensitiveAllowed) && !underAny(p, sensitivePrefixes) {
			add(Error, n.Pos, "%s holds a sensitive value (from ${secret.*} or a value the SOPS file's encrypted_regex selects), which is only allowed in file content, repo auth, script env and edits values: values on argv leak into ps and logs", ytree.JoinPath(p))
		}
		// files.<scope>.<source> keys are paths, not field names; edits keys belong to the edited file.
		if len(p) > 0 && n.IsString() && !n.Sensitive && n.Value != "" && plaintextKeyRe.MatchString(p[len(p)-1]) && !pathIs(p, "files", "*", "*") && !underAny(p, sensitivePrefixes) {
			add(Warning, n.Pos, "%s looks like a secret but is plaintext; use ${secret.<name>} from a SOPS file", ytree.JoinPath(p))
		}
		return true
	})
}

func matchesAny(p []string, patterns [][]string) bool {
	return slices.ContainsFunc(patterns, func(a []string) bool { return pathIs(p, a...) })
}
