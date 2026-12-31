// Package generation keeps a history of applies: each generation holds every input file and the state it produced,
// content-addressed, so a past configuration can be shown, compared, exported and applied again.
package generation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

const Kind = "generation"

// Scopes of a generation.
const (
	ScopeFull    = "full"
	ScopePartial = "partial"
	ScopeDestroy = "destroy"
)

type Input struct {
	// Path is relative to Spec.Base, with forward slashes.
	Path string `json:"path"`
	Blob string `json:"blob"`
	Mode string `json:"mode"`
}

type StateInfo struct {
	Path      string `json:"path"`
	Lineage   string `json:"lineage,omitempty"`
	Serial    int    `json:"serial"`
	Blob      string `json:"blob,omitempty"`
	Encrypted bool   `json:"encrypted,omitempty"`
}

type SpecInfo struct {
	Ref string `json:"ref,omitempty"`
	// Path is the absolute path of the root spec when it was recorded; Base is the directory the inputs are relative to.
	Path string `json:"path"`
	Base string `json:"base"`
	// RepoConfig is the msw.yaml that was in effect, when there was one.
	RepoConfig string `json:"repo_config,omitempty"`
}

type GitInfo struct {
	Commit string `json:"commit"`
	Dirty  bool   `json:"dirty,omitempty"`
}

type Change struct {
	Addr   string `json:"addr"`
	Action string `json:"action"`
	Label  string `json:"label,omitempty"`
	Result string `json:"result"`
}

type Counts struct {
	Create  int `json:"create,omitempty"`
	Update  int `json:"update,omitempty"`
	Delete  int `json:"delete,omitempty"`
	Adopt   int `json:"adopt,omitempty"`
	Failed  int `json:"failed,omitempty"`
	Skipped int `json:"skipped,omitempty"`
}

type Manifest struct {
	Kind         string            `json:"kind"`
	Number       int               `json:"number"`
	Created      string            `json:"created"`
	MswVersion   string            `json:"msw_version,omitempty"`
	Verb         string            `json:"verb"`
	RollbackOf   int               `json:"rollback_of,omitempty"`
	Scope        string            `json:"scope"`
	Selection    []string          `json:"selection,omitempty"`
	Vars         []string          `json:"vars,omitempty"`
	Reproducible bool              `json:"reproducible"`
	State        StateInfo         `json:"state"`
	Spec         SpecInfo          `json:"spec"`
	Git          *GitInfo          `json:"git,omitempty"`
	Remotes      []spec.RemoteInfo `json:"remotes,omitempty"`
	Inputs       []Input           `json:"inputs"`
	Changes      []Change          `json:"changes,omitempty"`
	Counts       Counts            `json:"counts"`

	// Locked is set on manifests that could not be decrypted.
	Locked bool `json:"-"`
}

// Store is the generation history of one state file.
type Store struct {
	Dir string
	// Codec encrypts manifests when Encrypt is set, and decrypts encrypted ones.
	Codec   state.Codec
	Encrypt bool
}

// DirFor is the history directory of the state file at statePath.
func DirFor(stateDir, statePath string) string {
	return filepath.Join(stateDir, "generations", state.Base(statePath))
}

var manifestRe = regexp.MustCompile(`^(\d{6,})\.yaml$`)

func (s *Store) manifestPath(n int) string    { return filepath.Join(s.Dir, fmt.Sprintf("%06d.yaml", n)) }
func (s *Store) objectPath(sum string) string { return filepath.Join(s.Dir, "objects", sum) }

// Numbers lists the recorded generations, oldest first.
func (s *Store) Numbers() ([]int, error) {
	ents, err := os.ReadDir(s.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range ents {
		if m := manifestRe.FindStringSubmatch(e.Name()); m != nil {
			n, _ := strconv.Atoi(m[1])
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out, nil
}

// Put stores data once under its sha256.
func (s *Store) Put(data []byte) (string, error) {
	h := sha256.Sum256(data)
	sum := hex.EncodeToString(h[:])
	p := s.objectPath(sum)
	if _, err := os.Stat(p); err == nil {
		return sum, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	return sum, state.WriteAtomic(p, data, 0o600)
}

// Object reads a stored blob.
func (s *Store) Object(sum string) ([]byte, error) {
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(sum) {
		return nil, fmt.Errorf("bad object id %q", sum)
	}
	return os.ReadFile(s.objectPath(sum))
}

// File is one input as read from disk.
type File struct {
	Data []byte
	Mode fs.FileMode
}

// Snapshot is everything a generation records.
type Snapshot struct {
	Manifest
	// Files maps absolute paths to their content.
	Files map[string]File
	// StateBytes is the state file as written.
	StateBytes []byte
	Now        time.Time
}

func commonDir(paths []string) string {
	if len(paths) == 0 {
		return "/"
	}
	base := filepath.Dir(paths[0])
	for _, p := range paths[1:] {
		for base != "/" && !strings.HasPrefix(p, base+"/") {
			base = filepath.Dir(base)
		}
	}
	return base
}

// Record writes a new generation and returns its manifest.
func (s *Store) Record(snap *Snapshot) (*Manifest, error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, err
	}
	nums, err := s.Numbers()
	if err != nil {
		return nil, err
	}
	m := snap.Manifest
	m.Kind = Kind
	m.Number = 1
	if len(nums) > 0 {
		m.Number = nums[len(nums)-1] + 1
	}
	m.Created = snap.Now.UTC().Format(time.RFC3339)
	paths := slices.Sorted(maps.Keys(snap.Files))
	if m.Spec.Path != "" {
		m.Spec.Base = commonDir(append(slices.Clone(paths), m.Spec.Path))
	} else {
		m.Spec.Base = commonDir(paths)
	}
	m.Inputs = nil
	for _, p := range paths {
		f := snap.Files[p]
		sum, err := s.Put(f.Data)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(m.Spec.Base, p)
		if err != nil {
			return nil, err
		}
		m.Inputs = append(m.Inputs, Input{Path: filepath.ToSlash(rel), Blob: sum, Mode: fmt.Sprintf("%04o", f.Mode.Perm())})
	}
	if snap.StateBytes != nil {
		sum, err := s.Put(snap.StateBytes)
		if err != nil {
			return nil, err
		}
		m.State.Blob, m.State.Encrypted = sum, state.IsEncrypted(snap.StateBytes)
	}
	data := yamlout.Marshal(ytree.FromValue(&m))
	p := s.manifestPath(m.Number)
	if s.Encrypt {
		if s.Codec == nil {
			return nil, errors.New("state.encrypt is set but encryption is unavailable")
		}
		// The state path picks the .sops.yaml creation rule, as for saved plans.
		if data, err = s.Codec.Encrypt(data, nil, m.State.Path); err != nil {
			return nil, fmt.Errorf("encrypt generation: %w", err)
		}
	}
	if err := state.WriteAtomic(p, data, 0o600); err != nil {
		return nil, err
	}
	return &m, nil
}

// Load reads generation n; an encrypted manifest that cannot be decrypted comes back Locked.
func (s *Store) Load(n int) (*Manifest, error) {
	p := s.manifestPath(n)
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("generation %d does not exist", n)
	}
	if err != nil {
		return nil, err
	}
	if state.IsEncrypted(data) {
		if s.Codec == nil {
			return &Manifest{Number: n, Locked: true}, nil
		}
		if data, err = s.Codec.Decrypt(data, p); err != nil {
			return &Manifest{Number: n, Locked: true}, nil
		}
	}
	t, err := ytree.Parse(p, data)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := ytree.Decode(t, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if m.Kind != Kind {
		return nil, fmt.Errorf("%s is not a generation manifest", p)
	}
	m.Number = n
	return &m, nil
}

// List loads every generation, oldest first.
func (s *Store) List() ([]*Manifest, error) {
	nums, err := s.Numbers()
	if err != nil {
		return nil, err
	}
	out := make([]*Manifest, 0, len(nums))
	for _, n := range nums {
		m, err := s.Load(n)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// Remove deletes generations and the objects nothing else uses.
func (s *Store) Remove(ns ...int) error {
	for _, n := range ns {
		if err := os.Remove(s.manifestPath(n)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("generation %d does not exist", n)
			}
			return err
		}
	}
	_, err := s.GC()
	return err
}

// Prune keeps the newest keep generations and returns the numbers it removed.
func (s *Store) Prune(keep int) ([]int, error) {
	nums, err := s.Numbers()
	if err != nil || keep <= 0 || len(nums) <= keep {
		return nil, err
	}
	drop := nums[:len(nums)-keep]
	return drop, s.Remove(drop...)
}

// GC removes objects no generation refers to. It does nothing while a manifest cannot be read.
func (s *Store) GC() (int, error) {
	ms, err := s.List()
	if err != nil {
		return 0, err
	}
	used := map[string]bool{}
	for _, m := range ms {
		if m.Locked {
			return 0, nil
		}
		used[m.State.Blob] = true
		for _, in := range m.Inputs {
			used[in.Blob] = true
		}
	}
	ents, err := os.ReadDir(filepath.Join(s.Dir, "objects"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		if !used[e.Name()] {
			if err := os.Remove(s.objectPath(e.Name())); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// StateOf decodes the state a generation recorded.
func (s *Store) StateOf(m *Manifest) (*state.State, error) {
	if m.State.Blob == "" {
		return nil, fmt.Errorf("generation %d has no state", m.Number)
	}
	data, err := s.Object(m.State.Blob)
	if err != nil {
		return nil, err
	}
	if state.IsEncrypted(data) {
		if s.Codec == nil {
			return nil, fmt.Errorf("generation %d: the state is encrypted and no key is available", m.Number)
		}
		if data, err = s.Codec.Decrypt(data, m.State.Path); err != nil {
			return nil, fmt.Errorf("generation %d: %w", m.Number, err)
		}
	}
	return state.Parse(filepath.Base(m.State.Path), data)
}

// Export writes the inputs of m under dir, at their paths relative to the spec base, and returns the root spec there.
func (s *Store) Export(m *Manifest, dir string) (string, error) {
	for _, in := range m.Inputs {
		rel := filepath.FromSlash(in.Path)
		if !filepath.IsLocal(rel) {
			return "", fmt.Errorf("generation %d: input %s escapes the export directory", m.Number, in.Path)
		}
		data, err := s.Object(in.Blob)
		if err != nil {
			return "", err
		}
		mode, err := strconv.ParseUint(in.Mode, 8, 32)
		if err != nil {
			mode = 0o644
		}
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		if err := state.WriteAtomic(p, data, fs.FileMode(mode)); err != nil {
			return "", err
		}
	}
	rel, err := filepath.Rel(m.Spec.Base, m.Spec.Path)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, rel), nil
}

// Origin maps a path inside an export of m at dir back to where the file was when m was recorded.
func Origin(m *Manifest, dir string) func(string) string {
	return func(p string) string {
		if p == dir {
			return m.Spec.Base
		}
		if rest, ok := strings.CutPrefix(p, dir+string(filepath.Separator)); ok {
			return filepath.Join(m.Spec.Base, rest)
		}
		return p
	}
}
