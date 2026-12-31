package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"msw/internal/buildinfo"
	"msw/internal/config"
	"msw/internal/engine"
	"msw/internal/generation"
	"msw/internal/planfile"
	"msw/internal/resource"
	"msw/internal/secrets"
	"msw/internal/source"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/ytree"
)

// peekName reads the name: of a root spec without loading it, so a broken spec still finds its state.
func peekName(path string, dec config.Decrypt) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if secrets.IsSopsFile(path, data) && dec != nil {
		if data, err = dec(path, data); err != nil {
			return ""
		}
	}
	t, err := ytree.Parse(path, data)
	if err != nil || !t.IsMap() {
		return ""
	}
	if n := t.Get("name"); n.IsString() {
		return n.Value
	}
	return ""
}

func generationStore(c config.Config, codec state.Codec, statePath string) *generation.Store {
	return &generation.Store{Dir: generation.DirFor(stateDir(), statePath), Codec: codec, Encrypt: c.State.Encrypt}
}

// Generations is the history of the session's state file.
func (s *Session) Generations() *generation.Store {
	return generationStore(s.Config.Config, s.Hooks.StateCodec, s.StatePath())
}

// FindGenerations locates the generation history of the spec the flags name without loading the spec,
// so it works while the current spec is broken. It returns the store and the state file path.
func FindGenerations(ctx context.Context, f Flags, sys System, warn io.Writer) (*generation.Store, string, error) {
	h, userCfg, err := HooksFor(f, warn)
	if err != nil {
		return nil, "", err
	}
	host := sys.DetectFacts(ctx).Hostname
	ref, err := specRef(f, userCfg.Config, host, h.Decryptor.Decrypt)
	if err != nil {
		return nil, "", err
	}
	locs, err := h.Resolver.Resolve(ctx, nil, ref)
	if err != nil {
		return nil, "", fmt.Errorf("spec %s: %w", ref, err)
	}
	if len(locs) != 1 {
		return nil, "", fmt.Errorf("spec %s: not found", ref)
	}
	loc := locs[0]
	sp := statePathFor(f, userCfg.Config, peekName(loc.Path, h.Decryptor.Decrypt), loc.Path, loc.Remote)
	return generationStore(userCfg.Config, h.StateCodec, sp), sp, nil
}

// openGeneration exports the generation the flags name and points the session at the exported spec.
func (s *Session) openGeneration(userCfg *config.Resolved, warn io.Writer) error {
	n := s.Flags.Generation
	if s.SpecLoc.Remote != nil {
		return fmt.Errorf("--generation needs a local spec; %s is remote", s.SpecLoc.Display)
	}
	orig := s.SpecPath
	sp := statePathFor(s.Flags, userCfg.Config, peekName(orig, s.Hooks.Decryptor.Decrypt), orig, nil)
	store := generationStore(userCfg.Config, s.Hooks.StateCodec, sp)
	m, err := store.Load(n)
	if err != nil {
		return err
	}
	switch {
	case m.Locked:
		return fmt.Errorf("generation %d is encrypted and no key can decrypt it", n)
	case !m.Reproducible:
		return fmt.Errorf("generation %d used a remote source without a pinned commit and cannot be restored", n)
	}
	given := planfile.VarNames(s.Flags.Vars)
	var missing []string
	for _, v := range m.Vars {
		if !slices.Contains(given, v) {
			missing = append(missing, v)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("generation %d was applied with --var for %s; pass them again (values are not recorded)", n, strings.Join(missing, ", "))
	}
	dir, err := os.MkdirTemp("", "msw-generation-")
	if err != nil {
		return err
	}
	s.genDir = dir
	root, err := store.Export(m, dir)
	if err != nil {
		return err
	}
	s.OrigSpecPath, s.origName, s.Generation, s.genStore = orig, peekName(orig, s.Hooks.Decryptor.Decrypt), m, store
	s.SpecPath = root
	s.SpecLoc = spec.Loc{Path: root, Display: s.SpecLoc.Display}
	s.RepoConfig = ""
	if rc := m.Spec.RepoConfig; rc != "" {
		if rel, err := filepath.Rel(m.Spec.Base, rc); err == nil {
			s.RepoConfig = filepath.Join(dir, rel)
		}
	}
	if len(m.Remotes) > 0 {
		s.Flags.Pins = source.PinsFor(m.Remotes)
		if s.Hooks, err = NewHooks(s.Flags, userCfg, warn); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) generationResources() map[resource.Address]resource.Attrs {
	st, err := s.genStore.StateOf(s.Generation)
	if err != nil {
		return nil
	}
	out := map[resource.Address]resource.Attrs{}
	for _, a := range st.Addresses() {
		out[a], _ = st.Get(a)
	}
	return out
}

func gitInfo(dir string) *generation.GitInfo {
	bin, err := exec.LookPath("git")
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // 5s
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return nil
	}
	g := &generation.GitInfo{Commit: strings.TrimSpace(string(out))}
	if st, err := exec.CommandContext(ctx, bin, "-C", dir, "status", "--porcelain").Output(); err == nil {
		g.Dirty = len(strings.TrimSpace(string(st))) > 0
	}
	return g
}

func addTree(files map[string]generation.File, p string) error {
	return filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			// The files module follows links to regular files in a source directory; record their content too.
			if fi, err := os.Stat(q); err != nil || !fi.Mode().IsRegular() {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}
		return addFile(files, q)
	})
}

func addFile(files map[string]generation.File, p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return addTree(files, p)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	files[p] = generation.File{Data: data, Mode: fi.Mode()}
	return nil
}

// GenerationInputs reads the spec, layers, sources and msw.yaml before an apply, so the generation records what was applied
// even if a file changes while the apply runs. It returns nil when no generation will be recorded.
func (s *Session) GenerationInputs() *GenerationInputs {
	if !s.Config.Config.Generations.Enabled || s.Store == nil || s.Flags.DryRun {
		return nil
	}
	in := &GenerationInputs{snap: &generation.Snapshot{Files: map[string]generation.File{}}}
	origin := func(p string) string { return p }
	if s.Generation != nil {
		origin = generation.Origin(s.Generation, s.genDir)
	}
	snap := in.snap
	m := &snap.Manifest
	m.Spec = generation.SpecInfo{Ref: s.Ref, Path: origin(s.SpecPath)}
	m.Reproducible = true
	remotes := map[string]spec.RemoteInfo{}
	for _, lf := range s.Spec.Loaded {
		if ri := lf.Loc.Remote; ri != nil {
			remotes[ri.URL+"@"+ri.Ref] = *ri
			continue
		}
		if err := s.addInput(snap, lf.Loc.Path, origin); err != nil {
			in.errs = append(in.errs, err)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(s.Spec.Sources)) {
		loc := s.Spec.Sources[k]
		if ri := loc.Remote; ri != nil {
			remotes[ri.URL+"@"+ri.Ref] = *ri
			continue
		}
		if err := s.addInput(snap, loc.Path, origin); err != nil && !errors.Is(err, fs.ErrNotExist) {
			in.errs = append(in.errs, err)
		}
	}
	if s.RepoConfig != "" {
		if err := s.addInput(snap, s.RepoConfig, origin); err == nil {
			m.Spec.RepoConfig = origin(s.RepoConfig)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(remotes)) {
		ri := remotes[k]
		if ri.Commit == "" {
			m.Reproducible = false
		}
		m.Remotes = append(m.Remotes, ri)
	}
	if len(in.errs) > 0 {
		m.Reproducible = false
	}
	if s.Generation == nil {
		m.Git = gitInfo(filepath.Dir(s.SpecPath))
	} else {
		m.Git = s.Generation.Git
	}
	return in
}

// GenerationInputs are the files of a run, read before it applies.
type GenerationInputs struct {
	snap *generation.Snapshot
	errs []error
}

// RecordGeneration writes a generation for an apply that changed something or failed; recording problems are returned, never fatal.
func (s *Session) RecordGeneration(in *GenerationInputs, verb string, p *engine.Plan, rep *engine.Report, only map[resource.Address]bool) (*generation.Manifest, error) {
	c := s.Config.Config
	if in == nil || rep == nil || rep.Applied+rep.Failed == 0 {
		return nil, nil
	}
	snap := in.snap
	snap.StateBytes, snap.Now = s.Store.Raw(), time.Now()
	m := &snap.Manifest
	m.MswVersion = buildinfo.Version
	m.Verb = strings.ToLower(verb)
	m.Scope = generation.ScopeFull
	if s.Generation != nil {
		m.Verb, m.RollbackOf = "rollback", s.Generation.Number
	}
	switch {
	case m.Verb == "destroy":
		m.Scope = generation.ScopeDestroy
	case len(s.Targets) > 0 || len(s.Flags.Skips) > 0 || only != nil:
		m.Scope = generation.ScopePartial
		for _, t := range s.Targets {
			m.Selection = append(m.Selection, "target "+t.Raw)
		}
		for _, k := range s.Flags.Skips {
			m.Selection = append(m.Selection, "skip "+k)
		}
		if only != nil {
			m.Selection = append(m.Selection, fmt.Sprintf("%d of %d changes approved", len(only), len(p.Pending())))
		}
	}
	m.Vars = planfile.VarNames(s.Flags.Vars)
	m.State = generation.StateInfo{Path: s.Store.Path, Lineage: s.State.Lineage, Serial: s.State.Serial}
	errs := in.errs
	for _, r := range rep.Results {
		ch := generation.Change{Addr: r.Addr.String(), Result: "ok"}
		if pc := p.ByAddr[r.Addr]; pc != nil {
			ch.Action, ch.Label = string(pc.Action), pc.Label
			countChange(&m.Counts, pc.Action, r)
		}
		switch {
		case r.Err != nil:
			ch.Result = "failed"
		case r.Skipped != "":
			ch.Result = "skipped"
		}
		m.Changes = append(m.Changes, ch)
	}
	store := s.Generations()
	rec, err := store.Record(snap)
	if err != nil {
		return nil, err
	}
	if _, err := store.Prune(c.Generations.Keep); err != nil {
		return rec, err
	}
	return rec, errors.Join(errs...)
}

func countChange(c *generation.Counts, a resource.Action, r resource.Result) {
	switch {
	case r.Err != nil:
		c.Failed++
	case r.Skipped != "":
		c.Skipped++
	case a == resource.Create:
		c.Create++
	case a == resource.Update || a == resource.Recreate:
		c.Update++
	case a.IsRemoval():
		c.Delete++
	case a == resource.Adopt:
		c.Adopt++
	}
}

func (s *Session) addInput(snap *generation.Snapshot, p string, origin func(string) string) error {
	files := map[string]generation.File{}
	if err := addFile(files, p); err != nil {
		return err
	}
	for q, f := range files {
		snap.Files[origin(q)] = f
	}
	return nil
}
