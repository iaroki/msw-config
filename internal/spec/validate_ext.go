package spec

import (
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"msw/internal/ytree"
)

var (
	itemNameRe  = regexp.MustCompile(`^[A-Za-z0-9_.@+-]+$`)
	envNameRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	blockNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	sha256Re    = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	commitRe    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	githubRe    = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// Edit formats.
const (
	FormatText = "text"
	FormatINI  = "ini"
	FormatKV   = "kv"
	FormatTOML = "toml"
	FormatJSON = "json"
)

// EditFormat is the format of an edits entry: as set, or inferred from the file name.
func EditFormat(dest string, e Edit) string {
	if e.Format != "" {
		return e.Format
	}
	switch strings.ToLower(path.Ext(dest)) {
	case ".json", ".jsonc":
		return FormatJSON
	case ".toml":
		return FormatTOML
	case ".ini":
		return FormatINI
	}
	return FormatText
}

// IsCommitRef reports whether a git ref is a full commit id.
func IsCommitRef(ref string) bool { return commitRe.MatchString(ref) }

// DownloadDest is where a downloads item installs: its dest, or ~/.local/bin/<name>.
func DownloadDest(name string, d Download) string {
	if d.Dest != "" {
		return d.Dest
	}
	return "~/.local/bin/" + name
}

func isDest(p string) bool { return strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "/") }

type addFunc = func(Level, ytree.Pos, string, ...any)

func validateExtensions(s *Spec, fileDests map[string]string, add addFunc) {
	validateSecrets(s, add)
	validateScripts(s, add)
	validateDownloads(s, add)
	validateGit(s, add)
	validateEdits(s, fileDests, add)
	checkContainment(s, fileDests, add)
}

func validateSecrets(s *Spec, add addFunc) {
	for _, name := range slices.Sorted(maps.Keys(s.Secrets)) {
		sec := s.Secrets[name]
		if !sec.IsRef() {
			continue
		}
		switch {
		case sec.Pass != "" && sec.Passage != "":
			add(Error, sec.Pos, "secrets.%s: set pass or passage, not both", name)
		case strings.HasPrefix(sec.Path(), "-"):
			add(Error, sec.Pos, "secrets.%s: %q is not a password store path", name, sec.Path())
		}
		if sec.Line < 0 {
			add(Error, sec.Pos, "secrets.%s: line must be 1 or more", name)
		}
		if sec.Line > 0 && sec.Field != "" {
			add(Error, sec.Pos, "secrets.%s: set line or field, not both", name)
		}
	}
}

func validateScripts(s *Spec, add addFunc) {
	for _, name := range slices.Sorted(maps.Keys(s.Scripts)) {
		sc := s.Scripts[name]
		if !itemNameRe.MatchString(name) {
			add(Error, sc.Pos, "scripts: %q may only use letters, digits and _.@+-", name)
		}
		if (sc.Run == "") == (sc.RunFile == "") {
			add(Error, sc.Pos, "scripts.%s: set exactly one of run and run_file", name)
		}
		if sc.Creates != "" && !isDest(sc.Creates) {
			add(Error, sc.Pos, "scripts.%s: creates must start with ~/ or /", name)
		}
		if sc.Timeout < 0 {
			add(Error, sc.Pos, "scripts.%s: timeout must be 0 or more", name)
		}
		if sc.Dir != "" && !isDest(sc.Dir) {
			add(Error, sc.Pos, "scripts.%s: dir must start with ~/ or /", name)
		}
		for _, k := range slices.Sorted(maps.Keys(sc.Env)) {
			if !envNameRe.MatchString(k) {
				add(Error, sc.Pos, "scripts.%s.env: %q is not a variable name", name, k)
			}
		}
		if sc.Sudo && len(sc.SensitiveEnv) > 0 {
			add(Error, sc.Pos, "scripts.%s: env %s holds a secret, which cannot reach a sudo script: sudo passes env on the command line", name, strings.Join(sc.SensitiveEnv, ", "))
		}
		for _, l := range append([]Loc{sc.RunSrc}, sc.WatchSrc...) {
			if l.Path != "" && (l.Remote == nil || l.Remote.Commit != "") && !exists(l.Path) {
				add(Error, sc.Pos, "scripts.%s: %s does not exist", name, l.Display)
			}
		}
		checkRequires(sc.Requires, sc.Pos, add)
	}
}

func validateDownloads(s *Spec, add addFunc) {
	for _, name := range slices.Sorted(maps.Keys(s.Downloads)) {
		d := s.Downloads[name]
		if !itemNameRe.MatchString(name) {
			add(Error, d.Pos, "downloads: %q may only use letters, digits and _.@+-", name)
		}
		switch {
		case (d.GitHub == "") == (d.URL == ""):
			add(Error, d.Pos, "downloads.%s: set exactly one of github and url", name)
		case d.URL != "" && !strings.HasPrefix(d.URL, "https://"):
			add(Error, d.Pos, "downloads.%s: url must use https", name)
		case d.GitHub != "" && !githubRe.MatchString(d.GitHub):
			add(Error, d.Pos, "downloads.%s: github must be owner/repo", name)
		}
		if d.Version != "" && d.GitHub == "" {
			add(Error, d.Pos, "downloads.%s: version is only used with github", name)
		}
		if d.Asset != "" && d.GitHub == "" {
			add(Error, d.Pos, "downloads.%s: asset is only used with github", name)
		}
		dest := DownloadDest(name, d)
		if !isDest(dest) {
			add(Error, d.Pos, "downloads.%s: dest must start with ~/ or /", name)
		}
		dir := strings.HasSuffix(dest, "/")
		if len(d.Links) > 0 && !dir {
			add(Error, d.Pos, "downloads.%s: links need a directory dest (ending in /)", name)
		}
		for _, l := range slices.Sorted(maps.Keys(d.Links)) {
			t := d.Links[l]
			if !isDest(l) {
				add(Error, d.Pos, "downloads.%s.links: %q must start with ~/ or /", name, l)
			}
			if t == "" || path.IsAbs(t) || path.Clean(t) == ".." || strings.HasPrefix(path.Clean(t), "../") {
				add(Error, d.Pos, "downloads.%s.links: %q must be a path inside the download", name, t)
			}
		}
		if d.Mode != "" && !modeRe.MatchString(d.Mode) {
			add(Error, d.Pos, "downloads.%s: mode %q is not an octal file mode", name, d.Mode)
		}
		if d.Sha256 != "" && !sha256Re.MatchString(d.Sha256) {
			add(Error, d.Pos, "downloads.%s: sha256 must be 64 hex digits", name)
		}
		if d.Extract != "" {
			if _, err := path.Match(d.Extract, ""); err != nil {
				add(Error, d.Pos, "downloads.%s: extract %q is not a valid glob", name, d.Extract)
			}
		}
		checkRequires(d.Requires, d.Pos, add)
	}
}

func validateGit(s *Spec, add addFunc) {
	for _, dest := range slices.Sorted(maps.Keys(s.Git)) {
		g := s.Git[dest]
		if !isDest(dest) {
			add(Error, g.Pos, "git: %q must start with ~/ or /", dest)
		}
		if g.Repo == "" {
			add(Error, g.Pos, "git.%s: repo is required", dest)
		}
		if strings.HasPrefix(g.Repo, "-") || strings.HasPrefix(g.Ref, "-") {
			add(Error, g.Pos, "git.%s: repo and ref must not start with -", dest)
		}
		if g.Depth < 0 {
			add(Error, g.Pos, "git.%s: depth must be 0 or more", dest)
		}
		if g.Depth > 0 && IsCommitRef(g.Ref) {
			add(Error, g.Pos, "git.%s: depth cannot be used with a commit ref", dest)
		}
		checkRequires(g.Requires, g.Pos, add)
	}
}

func validateEdits(s *Spec, fileDests map[string]string, add addFunc) {
	for _, dest := range slices.Sorted(maps.Keys(s.Edits)) {
		e := s.Edits[dest]
		at := func(format string, args ...any) {
			add(Error, e.Pos, "edits.%s: "+format, append([]any{dest}, args...)...)
		}
		if !isDest(dest) {
			add(Error, e.Pos, "edits: %q must start with ~/ or /", dest)
		}
		if strings.Contains(dest, "#") {
			add(Error, e.Pos, "edits: %q must not contain #", dest)
		}
		if src, ok := fileDests[dest]; ok {
			at("the file is managed whole by files (%s); edit the source instead", src)
		}
		f := EditFormat(dest, e)
		switch f {
		case FormatText, FormatINI, FormatKV, FormatTOML, FormatJSON:
		default:
			at("format must be ini, kv, toml, json or text")
		}
		if f == FormatText && (e.Set != nil || len(e.Unset) > 0) {
			at("set and unset need a format (ini, kv, toml or json)")
		}
		if e.Set != nil && !e.Set.IsMap() {
			at("set must be a map")
		}
		if f != FormatKV && (e.Separator != "" || e.Occurrence != "" || e.InsertBefore != "") {
			at("separator, occurrence and insert_before are only used with format kv")
		}
		if e.Occurrence != "" && e.Occurrence != "first" && e.Occurrence != "last" {
			at("occurrence must be first or last")
		}
		if e.InsertBefore != "" {
			if _, err := regexp.Compile(e.InsertBefore); err != nil {
				at("insert_before: %v", err)
			}
		}
		if f == FormatJSON && (len(e.Blocks) > 0 || len(e.Lines) > 0) {
			at("blocks and lines are not supported in json")
		}
		for _, b := range slices.Sorted(maps.Keys(e.Blocks)) {
			if !blockNameRe.MatchString(b) {
				at("block name %q may only use letters, digits and _.-", b)
			}
		}
		for _, l := range e.Lines {
			if strings.ContainsAny(l.Line, "\r\n") {
				add(Error, l.Pos, "edits.%s: a line must not contain a newline; use blocks", dest)
			}
			if l.Sensitive && l.Match == "" {
				add(Error, l.Pos, "edits.%s: a line with a secret needs match:, so the secret stays out of the resource address", dest)
			}
			if l.Match != "" {
				if _, err := regexp.Compile(l.Match); err != nil {
					add(Error, l.Pos, "edits.%s: match: %v", dest, err)
				}
			}
		}
		if e.Mode != "" && !modeRe.MatchString(e.Mode) {
			at("mode %q is not an octal file mode", e.Mode)
		}
		if e.Set == nil && len(e.Unset) == 0 && len(e.Blocks) == 0 && len(e.Lines) == 0 {
			add(Warning, e.Pos, "edits.%s changes nothing; set set, unset, blocks or lines", dest)
		}
		checkRequires(e.Requires, e.Pos, add)
	}
}

func cleanDestPath(d string) string {
	if strings.HasPrefix(d, "~/") {
		return "~" + path.Clean(d[1:])
	}
	return path.Clean(d)
}

func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// checkContainment reports a managed path inside a git clone or a downloads directory, where msw would fight itself.
func checkContainment(s *Spec, fileDests map[string]string, add addFunc) {
	type owned struct {
		what string
		pos  ytree.Pos
	}
	trees := map[string]owned{}
	for _, dest := range slices.Sorted(maps.Keys(s.Git)) {
		trees[cleanDestPath(dest)] = owned{"git." + dest, s.Git[dest].Pos}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Downloads)) {
		if d := DownloadDest(name, s.Downloads[name]); strings.HasSuffix(d, "/") {
			trees[cleanDestPath(d)] = owned{"downloads." + name, s.Downloads[name].Pos}
		}
	}
	paths := map[string]owned{}
	for dest, src := range fileDests {
		paths[cleanDestPath(dest)] = owned{"files " + src, ytree.Pos{}}
	}
	for dest, e := range s.Edits {
		paths[cleanDestPath(dest)] = owned{"edits." + dest, e.Pos}
	}
	for _, t := range slices.Sorted(maps.Keys(trees)) {
		for _, o := range slices.Sorted(maps.Keys(trees)) {
			if o != t && within(o, t) {
				add(Error, trees[o].pos, "%s is inside %s", trees[o].what, trees[t].what)
			}
		}
		for _, p := range slices.Sorted(maps.Keys(paths)) {
			if within(p, t) {
				add(Error, paths[p].pos, "%s is inside %s, which msw replaces as a whole", paths[p].what, trees[t].what)
			}
		}
	}
}
