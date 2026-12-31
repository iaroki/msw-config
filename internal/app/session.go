// Package app assembles a run: facts, config, spec, state, runtime and engine.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/facts"
	"msw/internal/generation"
	"msw/internal/modules"
	"msw/internal/modules/all"
	"msw/internal/resource"
	"msw/internal/runner"
	"msw/internal/secrets"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/ui"
	"msw/internal/ytree"
)

// Flags are the global and run flags shared by commands.
type Flags struct {
	Spec            string
	State           string
	Config          string
	Skips           []string
	NoDeps          bool
	Vars            []string
	Refresh         bool
	Offline         bool
	Identity        string
	SkipSensitive   bool
	ShowSensitive   bool
	Diff            bool
	AutoApprove     bool
	DryRun          bool
	FailFast        bool
	OnConflict      string
	AllowCollateral bool
	AllowDowngrade  bool
	AllowRoot       bool
	Quiet           bool
	Verbose         int
	OutputLevel     string
	Output          string
	Color           string
	// Pins replays remote source commits from a saved plan.
	Pins map[string]string
	// Generation plans against the inputs recorded by an earlier generation (rollback).
	Generation int
}

// System is the machine a session works against; tests replace parts of it.
type System struct {
	// Facts detects the machine; nil means facts.Detect.
	Facts func(context.Context) facts.Facts
	// Runner runs commands; nil means the local runner.
	Runner runner.Runner
	// Privilege asks for sudo or doas once per run; nil means runner.Privilege on the terminal.
	Privilege func(ctx context.Context, method string, keepalive time.Duration, interactive bool) (release func(), err error)
}

// DetectFacts describes this machine.
func (sys System) DetectFacts(ctx context.Context) facts.Facts {
	if sys.Facts != nil {
		return sys.Facts(ctx)
	}
	return facts.Detect(ctx)
}

// Options say what a command needs from Open.
type Options struct {
	Flags  Flags
	System System
	// Targets are the positional selectors.
	Targets []string
	// WithState locks and loads the state file.
	WithState bool
	// ResolveSecrets reads pass and passage secrets; without it they stay placeholders and never prompt.
	ResolveSecrets bool
	In             io.Reader
	Out            io.Writer
	Err            io.Writer
}

type Session struct {
	Flags  Flags
	Facts  facts.Facts
	Config *config.Resolved
	// Ref is the spec reference as given or discovered: -s, MSW_SPEC, the user config or <hostname>.yaml.
	Ref      string
	Spec     *spec.Spec
	SpecPath string
	SpecLoc  spec.Loc
	// RepoConfig is the msw.yaml in effect; empty when there is none.
	RepoConfig string
	Issues     spec.Issues
	Store      *state.Store
	State      *state.State
	Runtime    *modules.Runtime
	Engine     *engine.Engine
	Log        *slog.Logger
	Skips      []engine.Skip
	Targets    resource.Selectors
	Hooks      *Hooks
	// Prompt asks questions in interactive mode; nil in auto mode.
	Prompt *ui.Prompter
	// Status is the progress line on a terminal; nil elsewhere or with output.progress off.
	Status *ui.Status

	// OrigSpecPath is the root spec in the repo while the spec is loaded from a generation export.
	OrigSpecPath string
	// Generation is the generation being restored; nil outside rollbacks.
	Generation *generation.Manifest

	genStore *generation.Store
	genDir   string
	// origName is the name: of the repo spec, which picks the state file during a rollback.
	origName string
	sys      System
	errw     io.Writer
	skipSels resource.Selectors
	logFile  *os.File
	priv     *runner.Privilege
}

// Open loads everything a command needs. Close releases the state lock and the log file.
func Open(ctx context.Context, o Options) (*Session, error) {
	s := &Session{Flags: o.Flags, sys: o.System, errw: o.Err}
	if err := s.open(ctx, o); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Session) open(ctx context.Context, o Options) error {
	f := o.Flags
	s.Facts = o.System.DetectFacts(ctx)
	if s.Facts.Root && !f.AllowRoot {
		return errors.New("msw runs as your user and asks for sudo when needed; running as root is refused (use --allow-root in containers)")
	}
	userSrc, err := config.LoadFile(config.UserConfigPath(f.Config, os.Getenv), config.ScopeUser)
	if err != nil {
		return err
	}
	userCfg, err := resolveConfig(f, userSrc, nil, nil)
	if err != nil {
		return err
	}
	if s.Hooks, err = NewHooks(f, userCfg, o.Err); err != nil {
		return err
	}
	if s.Ref, err = specRef(f, userCfg.Config, s.Facts.Hostname, s.Hooks.Decryptor.Decrypt); err != nil {
		return err
	}
	locs, err := s.Hooks.Resolver.Resolve(ctx, nil, s.Ref)
	if err != nil {
		return fmt.Errorf("spec %s: %w", s.Ref, err)
	}
	if len(locs) != 1 {
		return fmt.Errorf("spec %s: not found", s.Ref)
	}
	s.SpecLoc = locs[0]
	s.SpecPath = locs[0].Path
	switch {
	case f.Generation > 0:
		if err := s.openGeneration(userCfg, o.Err); err != nil {
			return err
		}
		f = s.Flags
	case s.SpecLoc.Root != "":
		s.RepoConfig = filepath.Join(s.SpecLoc.Root, "msw.yaml")
	default:
		s.RepoConfig = config.FindRepoConfig(filepath.Dir(s.SpecPath))
	}
	var repoSrc *config.Source
	if s.RepoConfig != "" {
		if repoSrc, err = config.LoadFileWith(s.RepoConfig, config.ScopeRepo, s.Hooks.Decryptor.Decrypt); err != nil {
			return err
		}
		if repoSrc == nil {
			s.RepoConfig = ""
		}
	}
	vars, err := parseVars(f.Vars)
	if err != nil {
		return err
	}
	lo := spec.Options{Facts: s.Facts, Resolver: pinnedResolver{s.Hooks.Resolver, s.SpecLoc}, Decryptor: s.Hooks.Decryptor, Vars: vars}
	if o.ResolveSecrets && userCfg.Config.Secrets.Enabled {
		lo.SecretResolver = s.Hooks.PassResolver(ctx, userCfg, o.Err)
	}
	sp, err := spec.Load(ctx, s.SpecPath, lo)
	if err != nil {
		return err
	}
	s.Spec = sp
	s.Facts.Spec = sp.Cond.Facts.Spec
	sp.Tree.Walk(func(_ []string, n *ytree.Node) bool {
		if n.IsScalar() && n.Sensitive && n.Value != "" {
			s.Hooks.redactor.Add(n.Value)
		}
		return true
	})
	if s.Config, err = resolveConfig(f, userSrc, repoSrc, settingsSources(sp)); err != nil {
		return err
	}
	c := s.Config.Config
	if err := c.CheckBinaries(os.Getenv); err != nil {
		return err
	}
	// The hooks were built before msw.yaml and the spec could set state.unencrypted_regex.
	if err := s.Hooks.StateCodec.SetUnencryptedRegex(c.State.UnencryptedRegex); err != nil {
		return err
	}
	s.Issues = spec.Validate(sp, s.Facts)
	if c.Secrets.RequireEncrypted {
		s.Issues = append(s.Issues, spec.CheckEncrypted(sp)...)
	}
	if c.Output.Progress && ui.IsTerminal(o.Err) {
		s.Status = ui.NewStatus(o.Err, c.Output.Color == "always" || c.Output.Color == "auto" && os.Getenv("NO_COLOR") == "")
		s.errw = s.Status.Writer(o.Err)
	}
	s.Hooks.SetHold(s.Status.Hold)
	s.setupLog()
	if interactive(c, f, o.In, o.Out) {
		s.Prompt = &ui.Prompter{Ctx: ctx, In: o.In, Out: o.Err, Hold: s.Status.Hold}
	}
	if err := s.collectSkips(); err != nil {
		return err
	}
	if s.Targets, err = resource.ParseSelectors(o.Targets); err != nil {
		return err
	}
	if o.WithState {
		if err := s.openState(ctx); err != nil {
			return err
		}
	}
	s.buildRuntime()
	return nil
}

// pinnedResolver returns the already resolved root location instead of fetching it twice.
type pinnedResolver struct {
	spec.Resolver
	root spec.Loc
}

func (p pinnedResolver) Resolve(ctx context.Context, from *spec.Loc, ref string) ([]spec.Loc, error) {
	if from == nil && ref == p.root.Path {
		return []spec.Loc{p.root}, nil
	}
	return p.Resolver.Resolve(ctx, from, ref)
}

func settingsSources(sp *spec.Spec) []config.Source {
	var out []config.Source
	for _, lf := range sp.Loaded {
		st := lf.Settings
		if st == nil {
			continue
		}
		st = st.Clone()
		st.Delete("skip")
		scope, name := config.ScopeLayer, "layer "+lf.Loc.Display
		if lf.IsRoot {
			scope, name = config.ScopeSpec, "spec"
		}
		out = append(out, config.Source{Scope: scope, Name: name, Path: lf.Loc.Display, Tree: st})
	}
	return out
}

// UserConfig resolves defaults, the user config, environment and flag overrides, without a spec.
func UserConfig(f Flags) (*config.Resolved, error) {
	src, err := config.LoadFile(config.UserConfigPath(f.Config, os.Getenv), config.ScopeUser)
	if err != nil {
		return nil, err
	}
	return resolveConfig(f, src, nil, nil)
}

// ConfigAt is UserConfig plus the msw.yaml of the repo that holds dir, for commands that edit repo files without a spec.
func ConfigAt(f Flags, dir string) (*config.Resolved, error) {
	user, err := config.LoadFile(config.UserConfigPath(f.Config, os.Getenv), config.ScopeUser)
	if err != nil {
		return nil, err
	}
	ur, err := resolveConfig(f, user, nil, nil)
	if err != nil {
		return nil, err
	}
	var repo *config.Source
	if p := config.FindRepoConfig(dir); p != "" {
		if repo, err = config.LoadFileWith(p, config.ScopeRepo, decrypter(ur.Config)); err != nil {
			return nil, err
		}
	}
	return resolveConfig(f, user, repo, nil)
}

// LoadRepoConfig reads an msw.yaml, decrypting it with the user config's secret settings when it is SOPS-encrypted.
func LoadRepoConfig(f Flags, path string) (*config.Source, error) {
	r, err := UserConfig(f)
	if err != nil {
		return nil, err
	}
	return config.LoadFileWith(path, config.ScopeRepo, decrypter(r.Config))
}

func decrypter(c config.Config) config.Decrypt {
	d := &secrets.Decryptor{}
	if c.Secrets.Enabled {
		d = secrets.NewDecryptor(c.Secrets.SopsAgeKeyFile)
	}
	return d.Decrypt
}

// Interactive reports whether a command that opens no session may prompt.
func Interactive(f Flags, c config.Config, in io.Reader, out io.Writer) bool {
	return interactive(c, f, in, out)
}

func resolveConfig(f Flags, user, repo *config.Source, settings []config.Source) (*config.Resolved, error) {
	var srcs []config.Source
	for _, src := range []*config.Source{user, repo} {
		if src != nil {
			srcs = append(srcs, *src)
		}
	}
	srcs = append(srcs, settings...)
	values, names := f.settings()
	return config.Resolve(srcs, os.Getenv, values, names)
}

// settings maps flags to the config keys they override, with the flag names as origins.
func (f Flags) settings() (values, names map[string]string) {
	values, names = map[string]string{}, map[string]string{}
	set := func(key, value, flag string) {
		values[key], names[key] = value, flag
	}
	switch {
	case f.OutputLevel != "":
		set("output.level", f.OutputLevel, "--output-level")
	case f.Verbose >= 2:
		set("output.level", "trace", "-vv")
	case f.Verbose == 1:
		set("output.level", "debug", "-v")
	case f.Quiet:
		set("output.level", "warn", "-q")
	}
	if f.Output != "" {
		set("output.format", f.Output, "--output")
	}
	if f.Color != "" {
		set("output.color", f.Color, "--color")
	}
	if f.OnConflict != "" {
		set("apply.on_conflict", f.OnConflict, "--on-conflict")
	}
	if f.FailFast {
		set("apply.fail_fast", "true", "--fail-fast")
	}
	if f.AllowCollateral {
		set("apply.allow_collateral", "true", "--allow-collateral")
	}
	if f.AllowDowngrade {
		set("apply.allow_downgrade", "true", "--allow-downgrade")
	}
	if f.Identity != "" {
		set("secrets.sops_age_key_file", f.Identity, "--identity")
	}
	if f.Refresh {
		set("sources.ref_ttl", "0", "--refresh")
	}
	return values, names
}

// SpecRef is the spec Open would load: -s, MSW_SPEC, specs.<hostname> in the user config,
// the machines entry for the hostname in msw.yaml, then <repo>/<hostname>.yaml.
func SpecRef(f Flags, hostname string) (string, error) {
	r, err := UserConfig(f)
	if err != nil {
		return "", err
	}
	return specRef(f, r.Config, hostname, decrypter(r.Config))
}

func specRef(f Flags, c config.Config, host string, dec config.Decrypt) (string, error) {
	if f.Spec != "" {
		return f.Spec, nil
	}
	if v := os.Getenv("MSW_SPEC"); v != "" {
		return v, nil
	}
	if v, ok := c.Specs[host]; ok {
		if isURL(v) || filepath.IsAbs(config.ExpandPath(v)) || c.Repo == "" {
			return config.ExpandPath(v), nil
		}
		return filepath.Join(config.ExpandPath(c.Repo), v), nil
	}
	var tried []string
	for _, p := range DiscoveryRepoConfigs(c) {
		ref, ok, err := machineRef(p, host, dec)
		if err != nil {
			return "", err
		}
		if ok {
			return ref, nil
		}
		tried = append(tried, "machines in "+p)
	}
	if c.Repo != "" {
		p := filepath.Join(config.ExpandPath(c.Repo), host+".yaml")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		tried = append(tried, p)
	}
	if _, err := os.Stat(host + ".yaml"); err == nil {
		return host + ".yaml", nil
	}
	tried = append(tried, host+".yaml")
	return "", fmt.Errorf("no spec for host %q (tried %s); pass -s <spec>, set MSW_SPEC, add specs.%s to %s, map it under machines in msw.yaml, or rename the spec with msw spec mv <spec> %s",
		host, strings.Join(tried, ", "), host, config.UserConfigPath(f.Config, os.Getenv), host)
}

// DiscoveryRepoConfigs are the msw.yaml files whose machines discovery reads: the user config's repo, then the working directory's.
func DiscoveryRepoConfigs(c config.Config) []string {
	var dirs, out []string
	if c.Repo != "" {
		dirs = append(dirs, config.ExpandPath(c.Repo))
	}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	for _, d := range dirs {
		if p := config.FindRepoConfig(d); p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func machineRef(path, host string, dec config.Decrypt) (string, bool, error) {
	src, err := config.LoadFileWith(path, config.ScopeRepo, dec)
	if err != nil || src == nil {
		return "", false, err
	}
	r, err := config.Resolve([]config.Source{*src}, os.Getenv, nil, nil)
	if err != nil {
		return "", false, err
	}
	name, m, ok, err := r.Config.MachineFor(host)
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", path, err)
	}
	if !ok {
		return "", false, nil
	}
	return MachineSpecPath(path, name, m), true, nil
}

// MachineSpecPath is the spec a machines entry of the msw.yaml at cfgPath names: its spec, else <name>.yaml
// (or <name>.sops.yaml) next to msw.yaml.
func MachineSpecPath(cfgPath, name string, m config.Machine) string {
	dir := filepath.Dir(cfgPath)
	if m.Spec != "" {
		if isURL(m.Spec) {
			return m.Spec
		}
		p := config.ExpandPath(m.Spec)
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		return p
	}
	p := filepath.Join(dir, name+".yaml")
	if _, err := os.Stat(p); err != nil {
		if alt := filepath.Join(dir, name+".sops.yaml"); fileExists(alt) {
			return alt
		}
	}
	return p
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func isURL(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "git::")
}

func parseVars(vs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, v := range vs {
		k, val, ok := strings.Cut(v, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--var %q: expected key=value", v)
		}
		out[k] = val
	}
	return out, nil
}

// interactive: -y and MSW_AUTO always mean auto mode; otherwise the interactive setting, then TTY detection.
func interactive(c config.Config, f Flags, in io.Reader, out io.Writer) bool {
	if auto, _ := strconv.ParseBool(os.Getenv("MSW_AUTO")); f.AutoApprove || auto {
		return false
	}
	switch c.Interactive {
	case "always":
		return true
	case "never":
		return false
	}
	return ui.IsTerminal(in) && ui.IsTerminal(out)
}

// collectSkips merges -x flags, MSW_SKIP, settings.skip and the user config skip.<hostname>.
func (s *Session) collectSkips() error {
	add := func(sel, origin string) {
		if sel = strings.TrimSpace(sel); sel == "" || slices.ContainsFunc(s.Skips, func(x engine.Skip) bool { return x.Selector == sel }) {
			return
		}
		s.Skips = append(s.Skips, engine.Skip{Selector: sel, Origin: origin})
	}
	for _, x := range s.Flags.Skips {
		for part := range strings.SplitSeq(x, ",") {
			add(part, "flag -x")
		}
	}
	for part := range strings.SplitSeq(os.Getenv("MSW_SKIP"), ",") {
		add(part, "env MSW_SKIP")
	}
	if st := s.Spec.Tree.Lookup("settings", "skip"); st.IsSeq() {
		for _, it := range st.Items {
			add(it.Value, "settings.skip ("+it.Pos.String()+")")
		}
	}
	for _, x := range s.Config.Config.Skip[s.Facts.Hostname] {
		add(x, "user config skip."+s.Facts.Hostname)
	}
	for _, sk := range s.Skips {
		sel, err := resource.ParseSelector(sk.Selector)
		if err != nil {
			return fmt.Errorf("skip from %s: %w", sk.Origin, err)
		}
		s.skipSels = append(s.skipSels, sel)
	}
	return nil
}

// SetTargets replaces the positional selectors and rebuilds the engine.
func (s *Session) SetTargets(args []string) error {
	t, err := resource.ParseSelectors(args)
	if err != nil {
		return err
	}
	s.Targets = t
	s.buildRuntime()
	return nil
}

// StatePath is the state file of the session's spec, whether or not state was opened.
func (s *Session) StatePath() string {
	specPath, name := s.SpecPath, s.Spec.Name
	if s.OrigSpecPath != "" {
		specPath, name = s.OrigSpecPath, s.origName
	}
	return statePathFor(s.Flags, s.Config.Config, name, specPath, s.SpecLoc.Remote)
}

func statePathFor(f Flags, c config.Config, name, specPath string, remote *spec.RemoteInfo) string {
	if f.State != "" {
		return config.ExpandPath(f.State)
	}
	if name == "" {
		name = strings.TrimSuffix(strings.TrimSuffix(filepath.Base(specPath), ".yaml"), ".sops")
	}
	if p, ok := c.StatePaths[name]; ok {
		return config.ExpandPath(p)
	}
	if remote != nil {
		return remoteStatePath(*remote)
	}
	return state.PathFor(specPath)
}

func stateDir() string { return config.StateDir(os.Getenv) }

func (s *Session) openState(ctx context.Context) error {
	c := s.Config.Config
	s.Store = &state.Store{
		Path:      s.StatePath(),
		BackupDir: filepath.Join(stateDir(), "backups"),
		Backups:   c.State.Backups,
		Encrypt:   c.State.Encrypt,
		Codec:     s.Hooks.StateCodec,
		Format:    restyle,
	}
	if err := s.Store.Lock(ctx); err != nil {
		return err
	}
	st, err := s.Store.Load(filepath.Base(s.SpecPath))
	if err != nil {
		return err
	}
	if err := st.CheckHost(s.Facts.MachineID, s.Facts.Hostname); err != nil {
		return err
	}
	st.Host = state.Host{Hostname: s.Facts.Hostname, Machine: s.Facts.MachineID, OS: s.Facts.OS, Distro: strings.TrimSpace(s.Facts.Distro + " " + s.Facts.Version)}
	st.Spec = filepath.Base(s.SpecPath)
	if ri := s.SpecLoc.Remote; ri != nil {
		st.Source = &spec.RemoteInfo{URL: ri.URL, Ref: ri.Ref, Commit: ri.Commit}
	}
	s.State = st
	return nil
}

func (s *Session) buildRuntime() {
	c := s.Config.Config
	run := s.sys.Runner
	if run == nil {
		stream := &runner.RedactWriter{W: s.errw, Redact: s.Hooks.Redact}
		run = &runner.Local{Method: c.Privilege.Method, IsRoot: s.Facts.Root, DryRun: s.Flags.DryRun, Privilege: s.privilege(), Stdout: stream, Stderr: stream}
	}
	run = &runner.Logged{Runner: run, Method: c.Privilege.Method, Log: s.Log, Redact: s.Hooks.Redact}
	rt := &modules.Runtime{
		Facts:  s.Facts,
		Spec:   s.Spec,
		Config: &c,
		Run:    run,
		Log:    s.Log,
		State:  s.State,
		Opts: modules.Options{
			DryRun:          s.Flags.DryRun,
			Interactive:     s.Interactive(),
			AllowDowngrade:  c.Apply.AllowDowngrade,
			AllowCollateral: c.Apply.AllowCollateral,
			OnConflict:      c.Apply.OnConflict,
			SkipSensitive:   s.Flags.SkipSensitive || c.Secrets.OnMissingKey == "skip" || !c.Secrets.Enabled,
			ShowSensitive:   s.Flags.ShowSensitive,
			Diff:            s.Flags.Diff,
			FailFast:        c.Apply.FailFast,
			AllowRoot:       s.Flags.AllowRoot,
			Offline:         s.Flags.Offline,
		},
		StateDir:    stateDir(),
		Secrets:     s.Hooks.secrets,
		HTTP:        &http.Client{Timeout: 2 * time.Minute},
		Materialize: s.Hooks.Resolver.Materialize,
		Hold:        s.Status.Hold,
		Binary: func(name string) (string, error) {
			b, err := c.ResolveBinary(name, os.Getenv)
			return b.Path, err
		},
	}
	if s.Store != nil {
		rt.StatePath = s.Store.Path
	} else if s.Spec != nil {
		rt.StatePath = s.StatePath()
	}
	if s.Generation != nil {
		rt.Generation, rt.Origin = s.generationResources(), generation.Origin(s.Generation, s.genDir)
	}
	if s.Prompt != nil {
		rt.Opts.Prompt = s.Prompt
	}
	s.Runtime = rt
	st := s.State
	if st == nil {
		st = state.New(filepath.Base(s.SpecPath))
	}
	s.Engine = &engine.Engine{RT: rt, Modules: all.Modules(), State: st, Opts: engine.Options{Targets: s.Targets, Skips: s.skipSels, SkipOrigins: s.Skips, NoDeps: s.Flags.NoDeps}, Task: s.Status.Task}
}

// Interactive reports whether prompts are allowed.
func (s *Session) Interactive() bool { return s.Prompt != nil }

// RefreshEngine rebuilds the runtime and engine, so the next plan observes the system again.
func (s *Session) RefreshEngine() { s.buildRuntime() }

// ClearSpec plans as if the spec declared nothing, keeping its settings: every state resource is removed or forgotten.
func (s *Session) ClearSpec() {
	t := ytree.NewMap()
	if st := s.Spec.Tree.Get("settings"); st != nil {
		t.Set("settings", st.Clone())
	}
	s.Spec = &spec.Spec{
		Kind:     spec.KindSpec,
		Version:  spec.SupportedVersion,
		Name:     s.Spec.Name,
		Settings: s.Spec.Settings,
		Tree:     t,
		Root:     s.Spec.Root,
		Loaded:   s.Spec.Loaded,
		Sources:  map[string]spec.Loc{},
	}
	s.Issues = nil
	s.buildRuntime()
}

// Plan runs the planner and fills the header and warnings.
func (s *Session) Plan(ctx context.Context) (*engine.Plan, error) {
	if s.Issues.HasErrors() {
		return nil, s.Issues.Err()
	}
	s.Status.Task("checking style")
	var lintIssues spec.Issues
	if s.Generation == nil {
		lintIssues = s.Lint(ctx)
	}
	if lintIssues.HasErrors() {
		return nil, fmt.Errorf("lint.enforce is error and the spec has style problems:\n%w", lintIssues.Err())
	}
	p, err := s.Engine.Plan(ctx)
	if p == nil {
		return nil, err
	}
	p.Header = s.header()
	p.Warnings = append(p.Warnings, s.Runtime.TakeNotices()...)
	if n := len(lintIssues); n > 0 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%d style problem(s) in the spec files; run msw validate", n))
	}
	for _, i := range s.Issues {
		if i.Level == spec.Warning {
			p.Warnings = append(p.Warnings, strings.TrimPrefix(i.String(), "warning: "))
		}
	}
	for _, t := range s.Targets {
		if !s.matchesAny(t, p) {
			p.Warnings = append(p.Warnings, fmt.Sprintf("target %s matches nothing in the spec or state", t.Raw))
		}
	}
	return p, err
}

func (s *Session) matchesAny(t resource.Selector, p *engine.Plan) bool {
	for a := range p.Desired {
		if t.Match(a) {
			return true
		}
	}
	return len(s.Engine.State.Filter(t.Match)) > 0
}

func (s *Session) header() []string {
	h := []string{"spec: " + s.SpecLoc.Display}
	if ri := s.SpecLoc.Remote; ri != nil {
		h[0] = fmt.Sprintf("source: %s@%s (%s)", ri.Key, ri.Ref, ri.Commit[:min(7, len(ri.Commit))])
	}
	if s.Store != nil && s.State.Exists() && s.Store.Encrypt != s.Store.WasEncrypted() {
		if s.Store.Encrypt {
			h = append(h, "state: will be encrypted")
		} else {
			h = append(h, "state: will be decrypted")
		}
	}
	if len(s.Targets) > 0 {
		ts := make([]string, len(s.Targets))
		for i, t := range s.Targets {
			ts[i] = t.Raw
		}
		h = append(h, "targets: "+strings.Join(ts, " "))
	}
	return h
}

// Close releases the state lock and closes the log file.
func (s *Session) Close() {
	if s.genDir != "" {
		_ = os.RemoveAll(s.genDir)
	}
	if s.priv != nil {
		s.priv.Release()
	}
	if s.Store != nil {
		s.Store.Unlock()
	}
	if s.logFile != nil {
		_ = s.logFile.Close()
		if st, err := os.Stat(s.logFile.Name()); err == nil && st.Size() == 0 {
			_ = os.Remove(s.logFile.Name())
		}
	}
}

// SpecHash identifies the merged spec for saved-plan staleness checks; sensitive values enter it only as a keyed HMAC.
func (s *Session) SpecHash() string {
	var b strings.Builder
	var walk func(n *ytree.Node, p string)
	walk = func(n *ytree.Node, p string) {
		switch {
		case n.IsMap():
			keys := n.Keys()
			slices.Sort(keys)
			for _, k := range keys {
				walk(n.Get(k), p+"/"+k)
			}
		case n.IsSeq():
			for i, it := range n.Items {
				walk(it, fmt.Sprintf("%s[%d]", p, i))
			}
		case n.Sensitive:
			h, _ := s.Hooks.secrets.HMAC([]byte(n.Value))
			fmt.Fprintf(&b, "%s=(sensitive %s)\n", p, h)
		default:
			fmt.Fprintf(&b, "%s=%s\n", p, n.Value)
		}
	}
	walk(s.Spec.Tree, "")
	return sha256Hex([]byte(b.String()))
}
