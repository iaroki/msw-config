// Package config resolves msw's own settings from defaults, the user config,
// the repo config, spec and layer settings, environment variables and flags.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"msw/internal/ytree"
)

type Scope uint8

const (
	ScopeUser Scope = 1 << iota
	ScopeRepo
	ScopeLayer
	ScopeSpec

	scopeAll = ScopeUser | ScopeRepo | ScopeLayer | ScopeSpec
)

type valueType int

const (
	tString valueType = iota
	tBool
	tInt
	tList
	tMap
	tMapList
	tMachines
)

func isMapType(t valueType) bool { return t == tMap || t == tMapList || t == tMachines }

type keyDef struct {
	path   string
	typ    valueType
	scopes Scope
	def    any
	// dirDef computes a default that follows the XDG base directories, like the paths msw uses itself.
	dirDef func(getenv func(string) string) string
	enum   []string
}

var keys = []keyDef{
	{path: "repo", typ: tString, scopes: ScopeUser},
	{path: "specs", typ: tMap, scopes: ScopeUser},
	{path: "state_paths", typ: tMap, scopes: ScopeUser},
	{path: "skip", typ: tMapList, scopes: ScopeUser},
	{path: "machines", typ: tMachines, scopes: ScopeRepo},
	{path: "output.level", typ: tString, scopes: ScopeUser, def: "info", enum: []string{"error", "warn", "info", "debug", "trace"}},
	{path: "output.format", typ: tString, scopes: ScopeUser, def: "text", enum: []string{"text", "json"}},
	{path: "output.color", typ: tString, scopes: ScopeUser, def: "auto", enum: []string{"auto", "always", "never"}},
	{path: "output.show_unchanged", typ: tBool, scopes: ScopeUser, def: false},
	{path: "output.timestamps", typ: tBool, scopes: ScopeUser, def: false},
	{path: "output.progress", typ: tBool, scopes: ScopeUser, def: true},
	{path: "log.enabled", typ: tBool, scopes: ScopeUser, def: true},
	{path: "log.dir", typ: tString, scopes: ScopeUser, dirDef: func(getenv func(string) string) string { return filepath.Join(stateHome(getenv), "logs") }},
	{path: "log.level", typ: tString, scopes: ScopeUser, def: "debug", enum: []string{"error", "warn", "info", "debug", "trace"}},
	{path: "log.retention", typ: tString, scopes: ScopeUser, def: "720h"},
	{path: "interactive", typ: tString, scopes: ScopeUser, def: "auto", enum: []string{"auto", "always", "never"}},
	{path: "privilege.method", typ: tString, scopes: ScopeUser, def: "sudo", enum: []string{"sudo", "doas"}},
	{path: "privilege.keepalive", typ: tInt, scopes: ScopeUser, def: 60},
	{path: "binaries", typ: tMap, scopes: ScopeUser},
	{path: "secrets.enabled", typ: tBool, scopes: ScopeUser, def: true},
	{path: "secrets.sops_age_key_file", typ: tString, scopes: ScopeUser},
	{path: "secrets.on_missing_key", typ: tString, scopes: ScopeUser, def: "fail", enum: []string{"fail", "skip"}},
	{path: "secrets.require_encrypted", typ: tBool, scopes: ScopeRepo | ScopeLayer | ScopeSpec, def: true},
	{path: "sources.allow", typ: tList, scopes: ScopeUser},
	{path: "sources.cache_dir", typ: tString, scopes: ScopeUser, dirDef: func(getenv func(string) string) string { return filepath.Join(cacheHome(getenv), "sources") }},
	{path: "sources.ref_ttl", typ: tInt, scopes: ScopeUser, def: 300},
	{path: "state.backups", typ: tInt, scopes: ScopeUser, def: 5},
	{path: "state.encrypt", typ: tBool, scopes: ScopeUser | ScopeRepo | ScopeSpec, def: false},
	{path: "state.unencrypted_regex", typ: tString, scopes: ScopeUser | ScopeRepo | ScopeSpec, def: "^(kind|version|lineage|serial)$"},
	{path: "lint.enforce", typ: tString, scopes: ScopeUser | ScopeRepo, def: "warn", enum: []string{"off", "warn", "error"}},
	{path: "lint.engine", typ: tString, scopes: ScopeUser | ScopeRepo, def: "builtin", enum: []string{"builtin", "yamllint"}},
	{path: "lint.config", typ: tString, scopes: ScopeUser | ScopeRepo, def: ".yamllint"},
	{path: "lint.fmt_after_write", typ: tBool, scopes: ScopeUser | ScopeRepo, def: true},
	{path: "removal.max_collateral", typ: tInt, scopes: scopeAll, def: 5},
	{path: "removal.protected", typ: tList, scopes: scopeAll},
	{path: "packages.autoremove", typ: tBool, scopes: scopeAll, def: false},
	{path: "packages.apt_cache_ttl", typ: tInt, scopes: scopeAll, def: 3600},
	{path: "packages.full_upgrade", typ: tBool, scopes: scopeAll, def: false},
	{path: "brew.installer_ref", typ: tString, scopes: scopeAll},
	{path: "brew.greedy", typ: tBool, scopes: scopeAll, def: false},
	{path: "apply.fail_fast", typ: tBool, scopes: scopeAll, def: false},
	{path: "apply.on_conflict", typ: tString, scopes: scopeAll, def: "fail", enum: []string{"fail", "overwrite", "keep"}},
	{path: "apply.update", typ: tBool, scopes: scopeAll, def: false},
	{path: "apply.allow_collateral", typ: tBool, scopes: ScopeUser, def: false},
	{path: "apply.allow_downgrade", typ: tBool, scopes: ScopeUser, def: false},
	{path: "generations.enabled", typ: tBool, scopes: ScopeUser, def: true},
	{path: "generations.keep", typ: tInt, scopes: ScopeUser, def: 30},
	{path: "downloads.cache_dir", typ: tString, scopes: ScopeUser, dirDef: func(getenv func(string) string) string { return filepath.Join(cacheHome(getenv), "downloads") }},
	{path: "downloads.require_checksum", typ: tBool, scopes: scopeAll, def: false},
	{path: "dconf.ignore", typ: tList, scopes: ScopeUser | ScopeRepo},
}

// Config is the effective configuration.
type Config struct {
	Repo        string              `json:"repo,omitempty"`
	Specs       map[string]string   `json:"specs,omitempty"`
	StatePaths  map[string]string   `json:"state_paths,omitempty"`
	Skip        map[string][]string `json:"skip,omitempty"`
	Machines    map[string]Machine  `json:"machines,omitempty"`
	Output      Output              `json:"output"`
	Log         Log                 `json:"log"`
	Interactive string              `json:"interactive"`
	Privilege   Privilege           `json:"privilege"`
	Binaries    map[string]string   `json:"binaries,omitempty"`
	Secrets     Secrets             `json:"secrets"`
	Sources     Sources             `json:"sources"`
	State       State               `json:"state"`
	Lint        Lint                `json:"lint"`
	Removal     Removal             `json:"removal"`
	Packages    Packages            `json:"packages"`
	Brew        Brew                `json:"brew"`
	Apply       Apply               `json:"apply"`
	Generations Generations         `json:"generations"`
	Downloads   Downloads           `json:"downloads"`
	Dconf       Dconf               `json:"dconf"`
}

type Generations struct {
	Enabled bool `json:"enabled"`
	Keep    int  `json:"keep"`
}

type Downloads struct {
	CacheDir        string `json:"cache_dir"`
	RequireChecksum bool   `json:"require_checksum"`
}

type Dconf struct {
	Ignore []string `json:"ignore,omitempty"`
}

// Machine maps a hostname to a spec in msw.yaml. The hostname is a value, not a key, so SOPS can encrypt it.
type Machine struct {
	Hostname string `json:"hostname"`
	// Spec defaults to <name>.yaml next to msw.yaml.
	Spec string `json:"spec,omitempty"`
}

type Output struct {
	Level         string `json:"level"`
	Format        string `json:"format"`
	Color         string `json:"color"`
	ShowUnchanged bool   `json:"show_unchanged"`
	Timestamps    bool   `json:"timestamps"`
	// Progress shows the running task on a terminal during plan and apply.
	Progress bool `json:"progress"`
}

type Log struct {
	Enabled   bool   `json:"enabled"`
	Dir       string `json:"dir"`
	Level     string `json:"level"`
	Retention string `json:"retention"`
}

type Privilege struct {
	Method    string `json:"method"`
	Keepalive int    `json:"keepalive"`
}

type Secrets struct {
	Enabled          bool   `json:"enabled"`
	SopsAgeKeyFile   string `json:"sops_age_key_file,omitempty"`
	OnMissingKey     string `json:"on_missing_key"`
	RequireEncrypted bool   `json:"require_encrypted"`
}

type Sources struct {
	Allow    []string `json:"allow,omitempty"`
	CacheDir string   `json:"cache_dir"`
	RefTTL   int      `json:"ref_ttl"`
}

type State struct {
	Backups          int    `json:"backups"`
	Encrypt          bool   `json:"encrypt"`
	UnencryptedRegex string `json:"unencrypted_regex"`
}

type Lint struct {
	Enforce       string `json:"enforce"`
	Engine        string `json:"engine"`
	Config        string `json:"config"`
	FmtAfterWrite bool   `json:"fmt_after_write"`
}

type Removal struct {
	MaxCollateral int      `json:"max_collateral"`
	Protected     []string `json:"protected,omitempty"`
}

type Packages struct {
	Autoremove  bool `json:"autoremove"`
	AptCacheTTL int  `json:"apt_cache_ttl"`
	FullUpgrade bool `json:"full_upgrade"`
}

type Brew struct {
	InstallerRef string `json:"installer_ref,omitempty"`
	Greedy       bool   `json:"greedy"`
}

type Apply struct {
	FailFast        bool   `json:"fail_fast"`
	OnConflict      string `json:"on_conflict"`
	Update          bool   `json:"update"`
	AllowCollateral bool   `json:"allow_collateral"`
	AllowDowngrade  bool   `json:"allow_downgrade"`
}

// Source is one config layer: a file tree, or settings from a spec or layer.
type Source struct {
	Scope Scope
	// Name is shown as the origin, e.g. "user", "repo", "spec".
	Name string
	Path string
	Tree *ytree.Node
	// Encrypted marks a SOPS file; Tree is its plaintext.
	Encrypted bool
}

// Resolved is the effective config and where each value came from.
type Resolved struct {
	Config  Config
	Origins map[string]string
	Files   []string
	tree    *ytree.Node
}

func scopeName(s Scope) string {
	switch s {
	case ScopeUser:
		return "user config"
	case ScopeRepo:
		return "repo config (msw.yaml)"
	case ScopeLayer:
		return "layer settings"
	case ScopeSpec:
		return "spec settings"
	}
	return "config"
}

func findKey(path string) (keyDef, bool) {
	for _, k := range keys {
		if k.path == path {
			return k, true
		}
	}
	return keyDef{}, false
}

// Keys lists every known key path.
func Keys() []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.path)
	}
	return out
}

// CheckTree validates a config tree against the key table and the given scope.
func CheckTree(t *ytree.Node, scope Scope, file string) error {
	if t.IsNull() {
		return nil
	}
	if !t.IsMap() {
		return ytree.Errorf(t.Pos, "%s: expected a map", file)
	}
	var errs []string
	var walk func(n *ytree.Node, prefix []string)
	walk = func(n *ytree.Node, prefix []string) {
		for _, e := range n.Entries {
			p := append(append([]string(nil), prefix...), e.Key)
			if len(prefix) == 0 && (e.Key == "kind" || e.Key == "version") && scope&(ScopeUser|ScopeRepo) != 0 {
				continue
			}
			path := strings.Join(p, ".")
			if kd, ok := findKey(path); ok {
				if kd.scopes&scope == 0 {
					errs = append(errs, fmt.Sprintf("%s: %s is not allowed in the %s (allowed in: %s)", e.KeyPos, path, scopeName(scope), scopesString(kd.scopes)))
					continue
				}
				if err := checkType(kd, e.Value); err != nil {
					errs = append(errs, fmt.Sprintf("%s: %s: %v", e.Value.Pos, path, err))
				}
				continue
			}
			switch {
			case !hasPrefix(path):
				errs = append(errs, fmt.Sprintf("%s: unknown setting %s", e.KeyPos, path))
			case e.Value.IsMap():
				walk(e.Value, p)
			case !e.Value.IsNull():
				errs = append(errs, fmt.Sprintf("%s: %s: expected a map", e.Value.Pos, path))
			}
		}
	}
	walk(t, nil)
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "\n"))
	}
	return nil
}

func hasPrefix(path string) bool {
	for _, k := range keys {
		if strings.HasPrefix(k.path, path+".") {
			return true
		}
	}
	return false
}

func scopesString(s Scope) string {
	var out []string
	for _, x := range []Scope{ScopeUser, ScopeRepo, ScopeLayer, ScopeSpec} {
		if s&x != 0 {
			out = append(out, scopeName(x))
		}
	}
	return strings.Join(out, ", ")
}

func checkType(kd keyDef, n *ytree.Node) error {
	switch kd.typ {
	case tString:
		if !n.IsScalar() {
			return fmt.Errorf("expected a string")
		}
		if kd.enum != nil && !slices.Contains(kd.enum, n.Value) {
			return fmt.Errorf("must be one of %s", strings.Join(kd.enum, ", "))
		}
	case tBool:
		if !n.IsScalar() || n.Type != ytree.BoolType {
			return fmt.Errorf("expected true or false")
		}
	case tInt:
		if !n.IsScalar() || n.Type != ytree.IntType {
			return fmt.Errorf("expected an integer")
		}
	case tList:
		if !n.IsSeq() {
			return fmt.Errorf("expected a list")
		}
	case tMap, tMapList:
		if !n.IsMap() {
			return fmt.Errorf("expected a map")
		}
	case tMachines:
		return checkMachines(n)
	}
	return nil
}

func checkMachines(n *ytree.Node) error {
	if !n.IsMap() {
		return fmt.Errorf("expected a map of machine names")
	}
	for _, e := range n.Entries {
		if !e.Value.IsMap() {
			return fmt.Errorf("%s: expected a map with hostname and an optional spec", e.Key)
		}
		for _, f := range e.Value.Entries {
			if f.Key != "hostname" && f.Key != "spec" {
				return fmt.Errorf("%s: unknown key %s (allowed: hostname, spec)", e.Key, f.Key)
			}
			if !f.Value.IsString() || f.Value.Value == "" {
				return fmt.Errorf("%s.%s: expected a non-empty string", e.Key, f.Key)
			}
		}
		if e.Value.Get("hostname") == nil {
			return fmt.Errorf("%s: hostname is required", e.Key)
		}
	}
	return nil
}

// MachineFor returns the name of the machines entry whose hostname is host.
func (c *Config) MachineFor(host string) (string, Machine, bool, error) {
	var names []string
	for name, m := range c.Machines {
		if m.Hostname == host {
			names = append(names, name)
		}
	}
	switch len(names) {
	case 0:
		return "", Machine{}, false, nil
	case 1:
		return names[0], c.Machines[names[0]], true, nil
	}
	sort.Strings(names)
	return "", Machine{}, false, fmt.Errorf("machines %s all have hostname %q", strings.Join(names, ", "), host)
}

// Resolve applies sources in order (later wins), then environment variables and flags.
// flags maps key paths to raw values; origin names come from flagNames.
func Resolve(sources []Source, getenv func(string) string, flags map[string]string, flagNames map[string]string) (*Resolved, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	r := &Resolved{Origins: map[string]string{}}
	values := map[string]*ytree.Node{}
	for _, k := range keys {
		def := k.def
		if k.dirDef != nil {
			def = k.dirDef(getenv)
		}
		if def != nil {
			values[k.path] = ytree.FromValue(def)
			r.Origins[k.path] = "default"
		}
	}
	for _, s := range sources {
		if s.Tree.IsNull() {
			continue
		}
		if err := CheckTree(s.Tree, s.Scope, s.Path); err != nil {
			return nil, err
		}
		if s.Path != "" && (s.Scope == ScopeUser || s.Scope == ScopeRepo) {
			r.Files = append(r.Files, s.Path)
		}
		for _, k := range keys {
			n := s.Tree.Lookup(strings.Split(k.path, ".")...)
			if n == nil {
				continue
			}
			values[k.path] = n
			origin := s.Name
			if p := n.Pos.String(); p != "" {
				origin += " (" + p + ")"
			}
			r.Origins[k.path] = origin
		}
	}
	for _, k := range keys {
		name := EnvName(k.path)
		v := getenv(name)
		if v == "" || isMapType(k.typ) {
			continue
		}
		n, err := parseRaw(k, v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		values[k.path] = n
		r.Origins[k.path] = "env " + name
	}
	for path, raw := range flags {
		k, ok := findKey(path)
		if !ok {
			return nil, fmt.Errorf("unknown setting %s", path)
		}
		n, err := parseRaw(k, raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", flagNames[path], err)
		}
		values[path] = n
		r.Origins[path] = "flag " + flagNames[path]
	}
	tree := ytree.NewMap()
	for _, k := range keys {
		n, ok := values[k.path]
		if !ok {
			continue
		}
		setPath(tree, strings.Split(k.path, "."), n)
	}
	r.tree = tree
	if err := ytree.Decode(tree, &r.Config); err != nil {
		return nil, err
	}
	return r, nil
}

// EnvName is the MSW_* variable for a key path.
func EnvName(path string) string {
	return "MSW_" + strings.ToUpper(strings.ReplaceAll(path, ".", "_"))
}

func parseRaw(k keyDef, v string) (*ytree.Node, error) {
	switch k.typ {
	case tBool:
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("expected true or false, got %q", v)
		}
		return ytree.NewBool(b), nil
	case tInt:
		i, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("expected an integer, got %q", v)
		}
		return ytree.NewInt(i), nil
	case tList:
		var parts []string
		for p := range strings.SplitSeq(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
		return ytree.NewStrings(parts...), nil
	case tMap, tMapList, tMachines:
		return nil, fmt.Errorf("map settings cannot be set from a flag or the environment")
	}
	if k.enum != nil && !slices.Contains(k.enum, v) {
		return nil, fmt.Errorf("must be one of %s, got %q", strings.Join(k.enum, ", "), v)
	}
	return ytree.NewString(v), nil
}

// ParseSetting parses a value for "msw config set": lists are comma-separated, and a map setting
// takes one entry, such as binaries.sops. It returns the tree path, which keeps a map entry's name whole.
func ParseSetting(key, raw string) ([]string, *ytree.Node, error) {
	if k, ok := findKey(key); ok {
		if isMapType(k.typ) {
			return nil, nil, fmt.Errorf("%s is a map; set one entry at a time, for example %s.<name>", key, key)
		}
		n, err := parseRaw(k, raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", key, err)
		}
		return strings.Split(key, "."), n, nil
	}
	for _, k := range keys {
		name, ok := strings.CutPrefix(key, k.path+".")
		if !ok || name == "" || !isMapType(k.typ) {
			continue
		}
		if k.typ == tMachines {
			i := strings.LastIndexByte(name, '.')
			if i <= 0 || (name[i+1:] != "hostname" && name[i+1:] != "spec") || raw == "" {
				return nil, nil, fmt.Errorf("%s: set one field of one machine, for example %s.<name>.hostname or %s.<name>.spec", key, k.path, k.path)
			}
			return []string{k.path, name[:i], name[i+1:]}, ytree.NewString(raw), nil
		}
		entry := keyDef{typ: tString}
		if k.typ == tMapList {
			entry.typ = tList
		}
		n, err := parseRaw(entry, raw)
		return append(strings.Split(k.path, "."), name), n, err
	}
	return nil, nil, fmt.Errorf("unknown setting %s (msw config show lists them)", key)
}

func setPath(t *ytree.Node, p []string, v *ytree.Node) {
	cur := t
	for _, k := range p[:len(p)-1] {
		next := cur.Get(k)
		if next == nil {
			next = ytree.NewMap()
			cur.Set(k, next)
		}
		cur = next
	}
	cur.Set(p[len(p)-1], v)
}

// Tree returns the effective config as a tree (for show and get).
func (r *Resolved) Tree() *ytree.Node { return r.tree.Clone() }

// Get returns the effective value of a key path and its origin.
func (r *Resolved) Get(path string) (*ytree.Node, string, bool) {
	n := r.tree.Lookup(strings.Split(path, ".")...)
	if n == nil {
		if _, ok := findKey(path); ok {
			return ytree.NewNull(), "unset", true
		}
		return nil, "", false
	}
	origin := r.Origins[path]
	if origin == "" {
		// A parent of leaf keys: report the leaves' origins.
		var parts []string
		for _, k := range Keys() {
			if strings.HasPrefix(k, path+".") && r.Origins[k] != "" && r.Origins[k] != "default" {
				parts = append(parts, k+": "+r.Origins[k])
			}
		}
		sort.Strings(parts)
		origin = strings.Join(parts, "; ")
	}
	return n, origin, true
}

// UserConfigPath returns the user config path: --config, MSW_CONFIG, then $XDG_CONFIG_HOME/msw/config.yaml or ~/.config/msw/config.yaml.
func UserConfigPath(flag string, getenv func(string) string) string {
	if flag != "" {
		return expand(flag)
	}
	if p := getenv("MSW_CONFIG"); p != "" {
		return expand(p)
	}
	return expand(filepath.Join(xdgHome(getenv, "XDG_CONFIG_HOME", "~/.config"), "config.yaml"))
}

// StateDir is msw's state directory: $XDG_STATE_HOME/msw or ~/.local/state/msw.
func StateDir(getenv func(string) string) string { return expand(stateHome(getenv)) }

func stateHome(getenv func(string) string) string {
	return xdgHome(getenv, "XDG_STATE_HOME", "~/.local/state")
}

func cacheHome(getenv func(string) string) string {
	return xdgHome(getenv, "XDG_CACHE_HOME", "~/.cache")
}

// xdgHome is msw's directory under an XDG base directory; ~ stays unexpanded so defaults display as written.
func xdgHome(getenv func(string) string, env, fallback string) string {
	if x := getenv(env); x != "" {
		return filepath.Join(x, "msw")
	}
	return filepath.Join(fallback, "msw")
}

// FindRepoConfig walks up from dir to the git root looking for msw.yaml.
func FindRepoConfig(dir string) string {
	d, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for {
		p := filepath.Join(d, "msw.yaml")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return ""
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

// Decrypt returns the plaintext of a SOPS-encrypted file.
type Decrypt func(path string, data []byte) ([]byte, error)

// LoadFile parses a kind: "config" file. A missing file returns nil, nil.
func LoadFile(path string, scope Scope) (*Source, error) {
	return LoadFileWith(path, scope, nil)
}

// LoadFileWith is LoadFile for a file that may be SOPS-encrypted; dec decrypts it.
func LoadFileWith(path string, scope Scope, dec Decrypt) (*Source, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := ytree.Parse(path, data)
	if err != nil {
		return nil, err
	}
	encrypted := IsSopsTree(t)
	if encrypted {
		if dec == nil {
			return nil, fmt.Errorf("%s is SOPS-encrypted and cannot be decrypted here", path)
		}
		plain, err := dec(path, data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if t, err = ytree.Parse(path, plain); err != nil {
			return nil, err
		}
		t.Delete("sops")
	}
	if t.IsNull() {
		return nil, nil
	}
	if k := t.Get("kind"); !k.IsString() || k.Value != "config" {
		return nil, fmt.Errorf("%s: expected kind: \"config\"", path)
	}
	if v := t.Get("version"); !v.IsScalar() || v.Type != ytree.IntType || v.Value != "1" {
		return nil, fmt.Errorf("%s: expected version: 1", path)
	}
	name := "user"
	if scope == ScopeRepo {
		name = "repo"
	}
	return &Source{Scope: scope, Name: name, Path: path, Tree: t, Encrypted: encrypted}, nil
}

// IsSopsTree reports whether a parsed file carries SOPS metadata.
func IsSopsTree(t *ytree.Node) bool {
	m := t.Get("sops")
	return m.IsMap() && m.Get("mac") != nil
}
