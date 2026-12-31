package spec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"msw/internal/facts"
	"msw/internal/ytree"
)

// Loc is where a spec, layer or file source lives. Remote snapshots are
// extracted to disk, so Path is always a local path.
type Loc struct {
	Path string
	// Display is the path shown in messages and provenance.
	Display string
	// Root confines relative references (remote snapshot root); empty for local files.
	Root   string
	Remote *RemoteInfo
}

// RemoteInfo identifies the snapshot a remote file came from.
type RemoteInfo struct {
	URL    string `json:"url"`
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
	// Key identifies the snapshot, for example github.com/o/r.
	Key string `json:"-"`
	// Rel is the file path inside the snapshot.
	Rel string `json:"-"`
}

func (l Loc) IsRemote() bool { return l.Remote != nil }

// Resolver turns references into locations. from is nil for the root reference.
type Resolver interface {
	Resolve(ctx context.Context, from *Loc, ref string) ([]Loc, error)
}

// Decryptor decrypts a SOPS file in memory.
type Decryptor interface {
	Decrypt(path string, data []byte) ([]byte, error)
}

// ErrNoKey marks a decryption failure caused by a missing key.
var ErrNoKey = errors.New("no decryption key")

const keyHint = "hint: set SOPS_AGE_KEY_FILE or --identity to an age key listed in the file's recipients"

// RequireDecrypted fails when a SOPS file loaded without its key, so its secrets are unknown.
func (s *Spec) RequireDecrypted() error {
	var files []string
	for _, f := range s.Loaded {
		if f.Undecrypted {
			files = append(files, f.Loc.Display)
		}
	}
	if len(files) == 0 {
		return nil
	}
	return fmt.Errorf("cannot decrypt %s: %w\n%s", strings.Join(files, ", "), ErrNoKey, keyHint)
}

type File struct {
	Loc  Loc
	Kind string
	Tree *ytree.Node
	// Sops is set for SOPS files; Undecrypted when the key was missing.
	Sops        bool
	Undecrypted bool
	IsRoot      bool
	Includes    []*File
	// Settings is the file's settings: after its conditions and interpolation, before the merge.
	Settings *ytree.Node
}

type Options struct {
	Facts     facts.Facts
	Resolver  Resolver
	Decryptor Decryptor
	// Vars from --var override spec and layer vars.
	Vars map[string]string
	Env  func(string) (string, bool)
	// SecretResolver reads password store secrets; nil leaves them as UnresolvedSecret placeholders.
	SecretResolver SecretResolver
}

type loader struct {
	ctx     context.Context
	opts    Options
	cond    Cond
	visited map[string]*File
	stack   []string
	order   []*File
	warn    []string
}

// Load reads a spec and everything it includes, then merges, filters,
// interpolates, decodes and validates it.
func Load(ctx context.Context, ref string, opts Options) (*Spec, error) {
	if opts.Resolver == nil {
		opts.Resolver = LocalResolver{}
	}
	if opts.Env == nil {
		opts.Env = os.LookupEnv
	}
	locs, err := opts.Resolver.Resolve(ctx, nil, ref)
	if err != nil {
		return nil, err
	}
	if len(locs) != 1 {
		return nil, fmt.Errorf("%s: expected exactly one spec file, found %d", ref, len(locs))
	}
	l := &loader{ctx: ctx, opts: opts, cond: Cond{Facts: opts.Facts}, visited: map[string]*File{}}
	root, err := l.load(locs[0], true)
	if err != nil {
		return nil, err
	}
	return l.finish(root)
}

func fileKey(loc Loc) string {
	if loc.Remote != nil {
		return loc.Remote.Key + "@" + loc.Remote.Commit + "/" + loc.Remote.Rel
	}
	return loc.Path
}

func (l *loader) load(loc Loc, isRoot bool) (*File, error) {
	key := fileKey(loc)
	if i := slices.Index(l.stack, key); i >= 0 {
		chain := make([]string, 0, len(l.stack)-i+1)
		for _, k := range l.stack[i:] {
			chain = append(chain, l.visited[k].Loc.Display)
		}
		chain = append(chain, loc.Display)
		return nil, fmt.Errorf("include cycle: %s", strings.Join(chain, " -> "))
	}
	if f, ok := l.visited[key]; ok {
		return f, nil
	}
	f, err := l.read(loc)
	if err != nil {
		return nil, err
	}
	f.IsRoot = isRoot
	l.visited[key] = f
	if err := checkKind(f, isRoot); err != nil {
		return nil, err
	}
	if isRoot {
		if err := checkMatch(f, l.opts.Facts); err != nil {
			return nil, err
		}
		l.cond.Spec = SpecNames(f)
		l.opts.Facts.Spec = SpecStem(f)
		l.cond.Facts.Spec = l.opts.Facts.Spec
	} else {
		ok, err := EvalWhen(f.Tree.Get("when"), l.cond)
		if err != nil {
			return nil, err
		}
		if !ok {
			return f, nil
		}
	}
	l.stack = append(l.stack, key)
	if inc := f.Tree.Get("include"); !inc.IsNull() {
		if err := l.includes(f, inc); err != nil {
			return nil, err
		}
	}
	l.stack = l.stack[:len(l.stack)-1]
	l.order = append(l.order, f)
	return f, nil
}

func (l *loader) includes(f *File, inc *ytree.Node) error {
	if !inc.IsSeq() {
		return ytree.Errorf(inc.Pos, "include: expected a list")
	}
	for _, it := range inc.Items {
		ref, when := "", (*ytree.Node)(nil)
		switch {
		case it.IsScalar():
			ref = it.Value
		case it.IsMap():
			for _, e := range it.Entries {
				switch e.Key {
				case "path":
					ref = e.Value.Value
				case "when":
					when = e.Value
				default:
					return ytree.Errorf(e.KeyPos, "include: unknown key %q (allowed: path, when)", e.Key)
				}
			}
		default:
			return ytree.Errorf(it.Pos, "include: expected a path or {path, when}")
		}
		if ref == "" {
			return ytree.Errorf(it.Pos, "include: empty path")
		}
		ok, err := EvalWhen(when, l.cond)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		locs, err := l.opts.Resolver.Resolve(l.ctx, &f.Loc, ref)
		if err != nil {
			return ytree.Errorf(it.Pos, "include %q: %v", ref, err)
		}
		if len(locs) == 0 && !hasGlob(ref) {
			return ytree.Errorf(it.Pos, "include %q: not found", ref)
		}
		for _, loc := range locs {
			if hasGlob(ref) && strings.HasSuffix(loc.Path, ".state.yaml") {
				continue
			}
			child, err := l.load(loc, false)
			if err != nil {
				return err
			}
			f.Includes = append(f.Includes, child)
		}
	}
	return nil
}

func hasGlob(s string) bool { return strings.ContainsAny(s, "*?[") }

func (l *loader) read(loc Loc) (*File, error) {
	data, err := os.ReadFile(loc.Path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", loc.Display, err)
	}
	f := &File{Loc: loc}
	tree, err := ytree.Parse(loc.Display, data)
	if err != nil {
		return nil, err
	}
	if IsSopsTree(tree) {
		f.Sops = true
		tree, err = l.decrypt(f, tree, data)
		if err != nil {
			return nil, err
		}
	}
	if !tree.IsMap() {
		return nil, fmt.Errorf("%s: expected a YAML map at the top level", loc.Display)
	}
	f.Tree = tree
	if k := tree.Get("kind"); k.IsScalar() {
		f.Kind = k.Value
	}
	return f, nil
}

// IsSopsTree reports whether a parsed file carries SOPS metadata.
func IsSopsTree(n *ytree.Node) bool {
	s := n.Get("sops")
	return s.IsMap() && (s.Get("mac") != nil || s.Get("version") != nil)
}

// EncPaths lists the key paths of ENC[...] values in a SOPS tree.
func EncPaths(n *ytree.Node) [][]string {
	var out [][]string
	n.Walk(func(p []string, c *ytree.Node) bool {
		if len(p) > 0 && p[0] == "sops" {
			return false
		}
		if c.IsScalar() && strings.HasPrefix(c.Value, "ENC[") {
			out = append(out, append([]string(nil), p...))
		}
		return true
	})
	return out
}

func (l *loader) decrypt(f *File, enc *ytree.Node, data []byte) (*ytree.Node, error) {
	paths := EncPaths(enc)
	var plain []byte
	var err error
	if l.opts.Decryptor == nil {
		err = ErrNoKey
	} else {
		plain, err = l.opts.Decryptor.Decrypt(f.Loc.Path, data)
	}
	tree := enc
	switch {
	case err == nil:
		if tree, err = ytree.Parse(f.Loc.Display, plain); err != nil {
			return nil, err
		}
	case errors.Is(err, ErrNoKey) && enc.Get("kind").IsScalar() && !strings.HasPrefix(enc.Get("kind").Value, "ENC["):
		// A partially encrypted file still loads; its encrypted values stay unknown.
		f.Undecrypted = true
		l.warn = append(l.warn, fmt.Sprintf("%s: cannot decrypt (%v); its sensitive values are unknown", f.Loc.Display, err))
	default:
		return nil, fmt.Errorf("%s: SOPS decryption failed: %w\n%s", f.Loc.Display, err, keyHint)
	}
	// A file that picks what to encrypt marks those values as secrets. A file encrypted as a whole only
	// hides its content: there only fields meant for secrets are sensitive, so package names and the like stay usable.
	selective := slices.ContainsFunc([]string{"encrypted_regex", "encrypted_suffix", "encrypted_comment_regex"}, func(k string) bool { return enc.Lookup("sops", k) != nil })
	tree.Delete("sops")
	for _, p := range paths {
		if n := tree.Lookup(p...); n != nil && (f.Undecrypted || selective || matchesAny(blockBody(p), secretFields)) {
			n.Sensitive = true
		}
	}
	return tree, nil
}

func checkKind(f *File, isRoot bool) error {
	d := f.Loc.Display
	if strings.HasSuffix(f.Loc.Path, ".state.yaml") || f.Kind == KindState {
		return fmt.Errorf("%s is a state file; pass the spec it belongs to", d)
	}
	switch f.Kind {
	case "":
		return fmt.Errorf("%s: missing kind (add kind: \"spec\" or kind: \"layer\")", d)
	case KindPlan:
		return fmt.Errorf("%s is a saved plan; run \"msw apply %s\"", d, d)
	case KindConfig:
		return fmt.Errorf("%s is an msw config file, not a spec", d)
	case KindLayer:
		if isRoot {
			return fmt.Errorf("%s: layers cannot be applied; apply a spec that includes it", d)
		}
		if m := f.Tree.Entry("match"); m != nil {
			return ytree.Errorf(m.KeyPos, "match is allowed only in specs; use when in layers")
		}
	case KindSpec:
		if !isRoot {
			return fmt.Errorf("%s: a spec cannot be included; move the shared part into a layer (kind: \"layer\")", d)
		}
		if w := f.Tree.Entry("when"); w != nil {
			return ytree.Errorf(w.KeyPos, "when is not allowed at the top of a spec; use match")
		}
	default:
		return fmt.Errorf("%s: unknown kind %q", d, f.Kind)
	}
	v := f.Tree.Get("version")
	if v == nil {
		return fmt.Errorf("%s: missing version (add version: 1)", d)
	}
	n, err := strconv.Atoi(v.Value)
	if v.Type != ytree.IntType || err != nil || n < 1 {
		return ytree.Errorf(v.Pos, "version must be a positive integer")
	}
	if n > SupportedVersion {
		return ytree.Errorf(v.Pos, "version %d is newer than this msw supports (%d); upgrade msw", n, SupportedVersion)
	}
	return nil
}

func checkMatch(f *File, fx facts.Facts) error {
	m := f.Tree.Get("match")
	ok, err := EvalWhen(m, Cond{Facts: fx})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s: this machine does not match the spec (match: %s); pick another spec with -s", f.Loc.Display, describeWhen(m))
	}
	return nil
}

// LocalResolver resolves local paths relative to the referencing file.
type LocalResolver struct {
	// Base is the directory for the root reference; empty means the working directory.
	Base string
}

func (r LocalResolver) Resolve(_ context.Context, from *Loc, ref string) ([]Loc, error) {
	if from != nil && from.Remote != nil {
		return ResolveInSnapshot(from, ref)
	}
	p := ExpandHome(ref)
	base := r.Base
	if from != nil {
		base = filepath.Dir(from.Path)
	}
	if !filepath.IsAbs(p) {
		if base == "" {
			wd, err := os.Getwd()
			if err != nil {
				return nil, err
			}
			base = wd
		}
		p = filepath.Join(base, p)
	}
	display := func(abs string) string {
		if from == nil {
			return filepath.Base(abs)
		}
		return displayRelativeTo(abs, from.Path, from.Display)
	}
	if hasGlob(ref) {
		matches, err := filepath.Glob(p)
		if err != nil {
			return nil, err
		}
		slices.Sort(matches)
		out := make([]Loc, 0, len(matches))
		for _, m := range matches {
			if st, err := os.Stat(m); err == nil && st.IsDir() {
				continue
			}
			out = append(out, Loc{Path: m, Display: display(m)})
		}
		return out, nil
	}
	if _, err := os.Stat(p); err != nil {
		return nil, err
	}
	return []Loc{{Path: p, Display: display(p)}}, nil
}

// ResolveInSnapshot resolves a relative reference inside a remote snapshot.
func ResolveInSnapshot(from *Loc, ref string) ([]Loc, error) {
	rel, err := snapshotRel(from, ref)
	if err != nil {
		return nil, err
	}
	if hasGlob(ref) {
		matches, err := filepath.Glob(filepath.Join(from.Root, filepath.FromSlash(rel)))
		if err != nil {
			return nil, err
		}
		slices.Sort(matches)
		var out []Loc
		for _, m := range matches {
			r, err := filepath.Rel(from.Root, m)
			if err != nil {
				return nil, err
			}
			if st, err := os.Stat(m); err == nil && !st.IsDir() {
				out = append(out, snapshotLoc(from, filepath.ToSlash(r)))
			}
		}
		return out, nil
	}
	loc := snapshotLoc(from, rel)
	if _, err := os.Stat(loc.Path); err != nil {
		return nil, fmt.Errorf("%s: not found in snapshot", loc.Display)
	}
	return []Loc{loc}, nil
}

// snapshotRel resolves ref against a remote file and keeps it inside the snapshot.
func snapshotRel(from *Loc, ref string) (string, error) {
	if filepath.IsAbs(ref) || strings.HasPrefix(ref, "~") {
		return "", fmt.Errorf("%s is remote and cannot reference the local path %q", from.Display, ref)
	}
	rel := path.Join(path.Dir(from.Remote.Rel), ref)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%q escapes the snapshot of %s", ref, from.Remote.Key)
	}
	return rel, nil
}

func snapshotLoc(from *Loc, rel string) Loc {
	ri := *from.Remote
	ri.Rel = rel
	return Loc{Path: filepath.Join(from.Root, filepath.FromSlash(rel)), Display: DisplayRemote(&ri), Root: from.Root, Remote: &ri}
}

// DisplayRemote renders a remote location for messages.
func DisplayRemote(ri *RemoteInfo) string {
	c := ri.Commit
	if len(c) > 7 {
		c = c[:7]
	}
	if c == "" {
		return ri.Key + "/" + ri.Rel
	}
	return ri.Key + "@" + c + "/" + ri.Rel
}

func displayRelativeTo(abs, fromPath, fromDisplay string) string {
	if filepath.IsAbs(fromDisplay) {
		return abs
	}
	// fromDisplay is relative to the working directory or repo root; keep the same base.
	baseAbs := strings.TrimSuffix(fromPath, filepath.FromSlash(fromDisplay))
	if baseAbs != fromPath {
		if r, err := filepath.Rel(baseAbs, abs); err == nil && !strings.HasPrefix(r, "..") {
			return filepath.ToSlash(r)
		}
	}
	return abs
}

// ExpandHome expands a leading ~/.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
