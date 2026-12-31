// Package spec loads, merges and validates spec and layer files.
package spec

import (
	"msw/internal/ytree"
)

const (
	KindSpec   = "spec"
	KindLayer  = "layer"
	KindState  = "state"
	KindPlan   = "plan"
	KindConfig = "config"

	// SupportedVersion is the newest spec format version.
	SupportedVersion = 1
)

// Spec is the merged, interpolated and condition-filtered result of a spec and its layers.
type Spec struct {
	Kind        string              `json:"kind"`
	Version     int                 `json:"version"`
	Name        string              `json:"name,omitempty"`
	Description string              `json:"description,omitempty"`
	Match       *ytree.Node         `json:"match,omitempty"`
	Include     []*ytree.Node       `json:"include,omitempty"`
	Vars        map[string]string   `json:"vars,omitempty"`
	Secrets     map[string]Secret   `json:"secrets,omitempty"`
	Settings    *ytree.Node         `json:"settings,omitempty"`
	Requires    map[string][]string `json:"requires,omitempty"`
	When        *ytree.Node         `json:"when,omitempty"`

	System    *System                           `json:"system,omitempty"`
	Repos     Repos                             `json:"repos,omitzero"`
	Packages  Packages                          `json:"packages,omitzero"`
	Users     []User                            `json:"users,omitempty"`
	Files     Files                             `json:"files,omitzero"`
	Services  map[string]Service                `json:"services,omitempty"`
	Dconf     map[string]map[string]*ytree.Node `json:"dconf,omitempty"`
	Scripts   map[string]Script                 `json:"scripts,omitempty"`
	Downloads map[string]Download               `json:"downloads,omitempty"`
	Git       map[string]GitRepo                `json:"git,omitempty"`
	Edits     map[string]Edit                   `json:"edits,omitempty"`
	Update    *Update                           `json:"update,omitempty"`
	Hooks     Hooks                             `json:"hooks,omitzero"`

	// Loaded data, not part of the YAML.
	Tree   *ytree.Node `json:"-"`
	Loaded []*File     `json:"-"`
	Root   *File       `json:"-"`
	Cond   Cond        `json:"-"`
	// Sources maps a files source key to its location.
	Sources  map[string]Loc `json:"-"`
	Warnings []string       `json:"-"`
	// PlaintextSecrets names the secrets: entries that were not SOPS-encrypted in their file.
	PlaintextSecrets []string `json:"-"`
	// UnknownPaths are the tree paths of sensitive values that could not be decrypted or resolved.
	UnknownPaths [][]string `json:"-"`

	secrets *secretStore
}

type System struct {
	Hostname  string `json:"hostname,omitempty"`
	Timezone  string `json:"timezone,omitempty"`
	Locale    string `json:"locale,omitempty"`
	Keymap    string `json:"keymap,omitempty"`
	HostsSync *bool  `json:"hosts_sync,omitempty"`
}

type Repos struct {
	Apt     map[string]AptRepo     `json:"apt,omitempty"`
	Dnf     map[string]DnfRepo     `json:"dnf,omitempty"`
	Release map[string]ReleaseRepo `json:"release,omitempty"`
	Copr    []string               `json:"copr,omitempty"`
	Enable  []string               `json:"enable,omitempty"`
}

type RepoAuth struct {
	Login    string `json:"login,omitempty"`
	Password string `json:"password,omitempty"`
}

type AptRepo struct {
	URIs           string    `json:"uris,omitempty"`
	Suites         string    `json:"suites,omitempty"`
	Components     string    `json:"components,omitempty"`
	Architectures  string    `json:"architectures,omitempty"`
	Types          string    `json:"types,omitempty"`
	KeyURL         string    `json:"key_url,omitempty"`
	Key            string    `json:"key,omitempty"`
	KeyFingerprint string    `json:"key_fingerprint,omitempty"`
	Source         string    `json:"source,omitempty"`
	Auth           *RepoAuth `json:"auth,omitempty"`
	Requires       []string  `json:"requires,omitempty"`
	Pos            ytree.Pos `json:"-" ytree:"pos"`
}

type DnfRepo struct {
	Name           string    `json:"name,omitempty"`
	Baseurl        string    `json:"baseurl,omitempty"`
	Metalink       string    `json:"metalink,omitempty"`
	Mirrorlist     string    `json:"mirrorlist,omitempty"`
	Gpgkey         string    `json:"gpgkey,omitempty"`
	Gpgcheck       *bool     `json:"gpgcheck,omitempty"`
	Enabled        *bool     `json:"enabled,omitempty"`
	KeyFingerprint string    `json:"key_fingerprint,omitempty"`
	Source         string    `json:"source,omitempty"`
	Auth           *RepoAuth `json:"auth,omitempty"`
	Requires       []string  `json:"requires,omitempty"`
	Pos            ytree.Pos `json:"-" ytree:"pos"`
}

// ReleaseRepo is a dnf repo shipped as a release package, such as rpmfusion-free-release.
type ReleaseRepo struct {
	Package        string    `json:"package"`
	URL            string    `json:"url"`
	KeyFingerprint string    `json:"key_fingerprint"`
	KeyURL         string    `json:"key_url,omitempty"`
	Requires       []string  `json:"requires,omitempty"`
	Pos            ytree.Pos `json:"-" ytree:"pos"`
}

type Packages struct {
	System  *PkgSection     `json:"system,omitempty"`
	Brew    *BrewSection    `json:"brew,omitempty"`
	Flatpak *FlatpakSection `json:"flatpak,omitempty"`
}

type PkgSection struct {
	Install   []PkgItem `json:"install,omitempty"`
	Remove    []string  `json:"remove,omitempty"`
	Exclude   []string  `json:"exclude,omitempty"`
	Exclusive bool      `json:"exclusive,omitempty"`
}

type BrewSection struct {
	PkgSection
	Init bool     `json:"init,omitempty"`
	Taps []string `json:"taps,omitempty"`
}

type FlatpakSection struct {
	PkgSection
	Init    bool                     `json:"init,omitempty"`
	Scope   string                   `json:"scope,omitempty"`
	Remotes map[string]FlatpakRemote `json:"remotes,omitempty"`
}

type FlatpakRemote struct {
	URL   string `json:"url"`
	Scope string `json:"scope,omitempty"`
}

// PkgItem is a package in any of its three forms, normalized to the full form.
type PkgItem struct {
	Name    string   `json:"name"`
	Version string   `json:"version,omitempty"`
	Hold    bool     `json:"hold,omitempty"`
	Repo    string   `json:"repo,omitempty"`
	Source  string   `json:"source,omitempty"`
	Sha256  string   `json:"sha256,omitempty"`
	Kind    string   `json:"kind,omitempty"`
	Branch  string   `json:"branch,omitempty"`
	Commit  string   `json:"commit,omitempty"`
	Remote  string   `json:"remote,omitempty"`
	Args    []string `json:"args,omitempty"`
	// Replaces, WeakDeps and ExcludePackages are dnf-only transaction options.
	Replaces        []string  `json:"replaces,omitempty"`
	WeakDeps        *bool     `json:"weak_deps,omitempty"`
	ExcludePackages []string  `json:"exclude_packages,omitempty"`
	Requires        []string  `json:"requires,omitempty"`
	Pos             ytree.Pos `json:"-" ytree:"pos"`
}

// DnfOnly names the dnf-only options an item sets.
func (p PkgItem) DnfOnly() []string {
	var out []string
	if len(p.Replaces) > 0 {
		out = append(out, "replaces")
	}
	if p.WeakDeps != nil {
		out = append(out, "weak_deps")
	}
	if len(p.ExcludePackages) > 0 {
		out = append(out, "exclude_packages")
	}
	return out
}

func (p *PkgItem) UnmarshalYTree(n *ytree.Node) error {
	if n.IsScalar() {
		*p = PkgItem{Name: n.Value, Pos: n.Pos}
		return nil
	}
	type plain PkgItem
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*p = PkgItem(v)
	if p.Name == "" {
		return ytree.Errorf(n.Pos, "package item needs a name")
	}
	return nil
}

func (p PkgItem) MarshalYTree() *ytree.Node {
	type plain PkgItem
	n := ytree.FromValue(plain(p))
	if len(n.Entries) == 1 {
		return ytree.NewString(p.Name)
	}
	return n
}

type User struct {
	Name         string      `json:"name"`
	Shell        string      `json:"shell,omitempty"`
	Groups       []GroupItem `json:"groups,omitempty"`
	RemoveGroups []string    `json:"remove_groups,omitempty"`
	Requires     []string    `json:"requires,omitempty"`
	Pos          ytree.Pos   `json:"-" ytree:"pos"`
}

type GroupItem struct {
	Name     string    `json:"name"`
	Requires []string  `json:"requires,omitempty"`
	Pos      ytree.Pos `json:"-" ytree:"pos"`
}

func (g *GroupItem) UnmarshalYTree(n *ytree.Node) error {
	if n.IsScalar() {
		*g = GroupItem{Name: n.Value, Pos: n.Pos}
		return nil
	}
	type plain GroupItem
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*g = GroupItem(v)
	if g.Name == "" {
		return ytree.Errorf(n.Pos, "group item needs a name")
	}
	return nil
}

func (g GroupItem) MarshalYTree() *ytree.Node {
	if len(g.Requires) == 0 {
		return ytree.NewString(g.Name)
	}
	type plain GroupItem
	return ytree.FromValue(plain(g))
}

type Files struct {
	User   map[string]FileEntry `json:"user,omitempty"`
	System map[string]FileEntry `json:"system,omitempty"`
}

// FileEntry is a files item; the map key is the source path.
type FileEntry struct {
	Dest     string   `json:"dest"`
	Method   string   `json:"method,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Owner    string   `json:"owner,omitempty"`
	Group    string   `json:"group,omitempty"`
	Decrypt  string   `json:"decrypt,omitempty"`
	OnChange string   `json:"on_change,omitempty"`
	Content  string   `json:"content,omitempty"`
	Ignore   []string `json:"ignore,omitempty"`
	Requires []string `json:"requires,omitempty"`

	Pos ytree.Pos `json:"-" ytree:"pos"`
	// Src is the resolved source location, filled by the loader.
	Src Loc `json:"-"`
	// Sensitive is set when the content comes from SOPS or interpolates a secret.
	Sensitive bool `json:"-"`
}

func (f *FileEntry) UnmarshalYTree(n *ytree.Node) error {
	if n.IsScalar() {
		*f = FileEntry{Dest: n.Value, Pos: n.Pos}
		return nil
	}
	type plain FileEntry
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*f = FileEntry(v)
	if f.Dest == "" {
		return ytree.Errorf(n.Pos, "file entry needs dest")
	}
	if m := n.Get("mode"); m != nil && (!m.IsString() || m.Octal) {
		return ytree.Errorf(m.Pos, "mode must be a quoted string, for example mode: \"0644\"")
	}
	f.Sensitive = n.Get("content").AnySensitive()
	return nil
}

type Service struct {
	Enabled  *bool     `json:"enabled,omitempty"`
	Running  *bool     `json:"running,omitempty"`
	Scope    string    `json:"scope,omitempty"`
	Package  string    `json:"package,omitempty"`
	Requires []string  `json:"requires,omitempty"`
	Pos      ytree.Pos `json:"-" ytree:"pos"`
}

type Update struct {
	Managers    []string `json:"managers,omitempty"`
	FullUpgrade bool     `json:"full_upgrade,omitempty"`
	Greedy      bool     `json:"greedy,omitempty"`
}

type Hooks struct {
	PreApply  []string `json:"pre_apply,omitempty"`
	PostApply []string `json:"post_apply,omitempty"`
}

// Secret is a secrets entry: a value, plain or SOPS-encrypted, or a reference to a pass or passage entry.
type Secret struct {
	Value   string    `json:"-"`
	Pass    string    `json:"pass,omitempty"`
	Passage string    `json:"passage,omitempty"`
	Line    int       `json:"line,omitempty"`
	Field   string    `json:"field,omitempty"`
	Pos     ytree.Pos `json:"-" ytree:"pos"`
}

// IsRef reports whether the secret comes from a password store.
func (s Secret) IsRef() bool { return s.Pass != "" || s.Passage != "" }

// Backend names the password store of a reference: pass or passage.
func (s Secret) Backend() string {
	if s.Passage != "" {
		return "passage"
	}
	return "pass"
}

// Path is the password store entry of a reference.
func (s Secret) Path() string {
	if s.Passage != "" {
		return s.Passage
	}
	return s.Pass
}

func (s *Secret) UnmarshalYTree(n *ytree.Node) error {
	if n.IsScalar() {
		*s = Secret{Value: n.Value, Pos: n.Pos}
		return nil
	}
	type plain Secret
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*s = Secret(v)
	return nil
}

// Script is a scripts item: a command run once and again when it or its watched files change.
type Script struct {
	Run      string            `json:"run,omitempty"`
	RunFile  string            `json:"run_file,omitempty"`
	Shell    string            `json:"shell,omitempty"`
	Creates  string            `json:"creates,omitempty"`
	Unless   string            `json:"unless,omitempty"`
	Undo     string            `json:"undo,omitempty"`
	Watch    []string          `json:"watch,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Sudo     bool              `json:"sudo,omitempty"`
	OnChange *bool             `json:"onchange,omitempty"`
	Dir      string            `json:"dir,omitempty"`
	Timeout  int               `json:"timeout,omitempty"`
	Requires []string          `json:"requires,omitempty"`
	Pos      ytree.Pos         `json:"-" ytree:"pos"`

	// RunSrc and WatchSrc are the resolved locations of run_file and watch, filled by the loader.
	RunSrc   Loc   `json:"-"`
	WatchSrc []Loc `json:"-"`
	// SensitiveEnv names the env entries that interpolate a secret or a sensitive var.
	SensitiveEnv []string `json:"-"`
}

func (s *Script) UnmarshalYTree(n *ytree.Node) error {
	if n.IsScalar() {
		*s = Script{Run: n.Value, Pos: n.Pos}
		return nil
	}
	type plain Script
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*s = Script(v)
	if env := n.Get("env"); env.IsMap() {
		for _, e := range env.Entries {
			if e.Value.AnySensitive() {
				s.SensitiveEnv = append(s.SensitiveEnv, e.Key)
			}
		}
	}
	return nil
}

// Download is a downloads item: a release asset or a URL installed as a file or a directory tree.
type Download struct {
	GitHub   string            `json:"github,omitempty"`
	URL      string            `json:"url,omitempty"`
	Version  string            `json:"version,omitempty"`
	Asset    string            `json:"asset,omitempty"`
	Extract  string            `json:"extract,omitempty"`
	Dest     string            `json:"dest,omitempty"`
	Mode     string            `json:"mode,omitempty"`
	Sha256   string            `json:"sha256,omitempty"`
	Links    map[string]string `json:"links,omitempty"`
	Force    bool              `json:"force,omitempty"`
	OnChange string            `json:"on_change,omitempty"`
	Requires []string          `json:"requires,omitempty"`
	Pos      ytree.Pos         `json:"-" ytree:"pos"`
}

func (d *Download) UnmarshalYTree(n *ytree.Node) error {
	type plain Download
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*d = Download(v)
	if m := n.Get("mode"); m != nil && (!m.IsString() || m.Octal) {
		return ytree.Errorf(m.Pos, "mode must be a quoted string, for example mode: \"0755\"")
	}
	return nil
}

// GitRepo is a git item; the map key is the clone destination.
type GitRepo struct {
	Repo       string    `json:"repo"`
	Ref        string    `json:"ref,omitempty"`
	Depth      int       `json:"depth,omitempty"`
	Submodules bool      `json:"submodules,omitempty"`
	Requires   []string  `json:"requires,omitempty"`
	Pos        ytree.Pos `json:"-" ytree:"pos"`
}

func (g *GitRepo) UnmarshalYTree(n *ytree.Node) error {
	if n.IsScalar() {
		*g = GitRepo{Repo: n.Value, Pos: n.Pos}
		return nil
	}
	type plain GitRepo
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*g = GitRepo(v)
	return nil
}

// Edit changes parts of a file msw does not own; the map key is the file.
type Edit struct {
	Format       string            `json:"format,omitempty" jsonschema:"enum=ini,enum=kv,enum=toml,enum=json,enum=text"`
	Separator    string            `json:"separator,omitempty"`
	IgnoreCase   bool              `json:"ignore_case,omitempty"`
	Occurrence   string            `json:"occurrence,omitempty" jsonschema:"enum=first,enum=last"`
	InsertBefore string            `json:"insert_before,omitempty"`
	Comment      string            `json:"comment,omitempty"`
	Mode         string            `json:"mode,omitempty"`
	Set          *ytree.Node       `json:"set,omitempty"`
	Unset        []string          `json:"unset,omitempty"`
	Blocks       map[string]string `json:"blocks,omitempty"`
	Lines        []EditLine        `json:"lines,omitempty"`
	OnChange     string            `json:"on_change,omitempty"`
	Requires     []string          `json:"requires,omitempty"`
	Pos          ytree.Pos         `json:"-" ytree:"pos"`

	// Node is the merged entry, kept for the sensitive flags of its values.
	Node *ytree.Node `json:"-"`
}

func (e *Edit) UnmarshalYTree(n *ytree.Node) error {
	type plain Edit
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*e = Edit(v)
	e.Node = n
	if m := n.Get("mode"); m != nil && (!m.IsString() || m.Octal) {
		return ytree.Errorf(m.Pos, "mode must be a quoted string, for example mode: \"0600\"")
	}
	return nil
}

// EditLine is a line an edit ensures; with Match it replaces the first matching line.
type EditLine struct {
	Line  string    `json:"line"`
	Match string    `json:"match,omitempty"`
	Pos   ytree.Pos `json:"-" ytree:"pos"`
	// Sensitive is set when the line interpolates a secret or a sensitive var.
	Sensitive bool `json:"-"`
}

func (l *EditLine) UnmarshalYTree(n *ytree.Node) error {
	if n.IsScalar() {
		*l = EditLine{Line: n.Value, Pos: n.Pos, Sensitive: n.Sensitive}
		return nil
	}
	type plain EditLine
	var v plain
	if err := ytree.Decode(n, &v); err != nil {
		return err
	}
	*l = EditLine(v)
	l.Sensitive = n.Get("line").AnySensitive()
	return nil
}

func (l EditLine) MarshalYTree() *ytree.Node {
	if l.Match == "" {
		return ytree.NewString(l.Line)
	}
	type plain EditLine
	return ytree.FromValue(plain(l))
}
