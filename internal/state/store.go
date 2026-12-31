package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"msw/internal/spec"
	"msw/internal/ytree"
)

// Codec encrypts and decrypts state files (SOPS); nil means plaintext.
type Codec interface {
	Encrypt(plain, prev []byte, path string) ([]byte, error)
	Decrypt(data []byte, path string) ([]byte, error)
}

type Store struct {
	Path      string
	BackupDir string
	Backups   int
	// Force makes the next Save write even when nothing changed (re-keying).
	Force bool
	// Encrypt writes the state through Codec.
	Encrypt bool
	Codec   Codec
	// Format restyles written files (used for SOPS output); optional.
	Format func([]byte) ([]byte, error)

	lock   *flock.Flock
	raw    []byte
	wasEnc bool
}

// IsEncrypted reports whether raw state bytes are a SOPS document.
func IsEncrypted(data []byte) bool {
	t, err := ytree.Parse("state", data)
	return err == nil && spec.IsSopsTree(t)
}

// Header reads the plaintext header fields that stay readable in encrypted state.
func Header(data []byte) (kind, lineage string, serial int, err error) {
	t, err := ytree.Parse("state", data)
	if err != nil {
		return "", "", 0, err
	}
	if k := t.Get("kind"); k != nil {
		kind = k.Value
	}
	if l := t.Get("lineage"); l != nil {
		lineage = l.Value
	}
	if s := t.Get("serial"); s != nil {
		serial, _ = strconv.Atoi(s.Value)
	}
	return kind, lineage, serial, nil
}

// pathKey identifies a state file by a short hash of its absolute path.
func pathKey(statePath string) string {
	abs, _ := filepath.Abs(statePath)
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:8])
}

// LockPath is outside the repo: $XDG_RUNTIME_DIR/msw/<hash>.lock, or the temp dir.
func LockPath(statePath string) string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" || runtime.GOOS == "darwin" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "msw", pathKey(statePath)+".lock")
}

// Lock takes the run lock without waiting; another msw run on the same state fails fast.
func (s *Store) Lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := LockPath(s.Path)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	l := flock.New(p)
	ok, err := l.TryLock()
	if err != nil {
		return fmt.Errorf("lock %s: %w", p, err)
	}
	if !ok {
		return fmt.Errorf("another msw run holds the lock for %s (%s)", s.Path, p)
	}
	s.lock = l
	return nil
}

func (s *Store) Unlock() {
	if s.lock != nil {
		_ = s.lock.Unlock()
		s.lock = nil
	}
}

// Load reads the state, or returns a new one when the file does not exist.
func (s *Store) Load(specName string) (*State, error) {
	s.raw, s.wasEnc = nil, false
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return New(specName), nil
	}
	if err != nil {
		return nil, err
	}
	s.raw = data
	plain := data
	if IsEncrypted(data) {
		s.wasEnc = true
		if s.Codec == nil {
			return nil, fmt.Errorf("%s is encrypted and no decryption is available", s.Path)
		}
		plain, err = s.Codec.Decrypt(data, s.Path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w\nhint: the state is SOPS-encrypted (state.encrypt); provide the age key with --identity or SOPS_AGE_KEY_FILE", s.Path, err)
		}
	}
	return Parse(s.Path, plain)
}

// WasEncrypted reports whether the loaded file was encrypted.
func (s *Store) WasEncrypted() bool { return s.wasEnc }

// Raw is the state file as last read or written, encrypted when the file is.
func (s *Store) Raw() []byte { return s.raw }

// Save writes the state atomically when it changed (or encryption mode changed),
// keeping a rolling backup of the previous file. Serial and last_apply move only when resources changed.
func (s *Store) Save(st *State, now time.Time) error {
	changed := !st.exists || st.Changed()
	if !changed && s.Encrypt == s.wasEnc && !s.Force {
		return nil
	}
	serial, last := st.Serial, st.LastApply
	if changed {
		st.Serial++
		st.LastApply = now.UTC().Format(time.RFC3339)
	}
	if err := s.write(st.Marshal()); err != nil {
		st.Serial, st.LastApply = serial, last
		return err
	}
	s.Force = false
	st.markSaved()
	return nil
}

func (s *Store) write(data []byte) error {
	if s.Encrypt {
		if s.Codec == nil {
			return errors.New("state.encrypt is set but encryption is unavailable")
		}
		var prev []byte
		if s.wasEnc {
			prev = s.raw
		}
		enc, err := s.Codec.Encrypt(data, prev, s.Path)
		if err != nil {
			return fmt.Errorf("encrypt state: %w", err)
		}
		data = enc
	}
	if s.Format != nil {
		if f, err := s.Format(data); err == nil {
			data = f
		}
	}
	if err := s.backup(); err != nil {
		return err
	}
	if err := WriteAtomic(s.Path, data, 0o644); err != nil {
		return err
	}
	s.raw = data
	s.wasEnc = s.Encrypt
	return nil
}

func (s *Store) backup() error {
	if s.Backups <= 0 || s.BackupDir == "" || s.raw == nil {
		return nil
	}
	if err := os.MkdirAll(s.BackupDir, 0o700); err != nil {
		return err
	}
	base := backupBase(s.Path)
	name := fmt.Sprintf("%s.%s.yaml", base, time.Now().UTC().Format("20060102T150405.000000000"))
	if err := os.WriteFile(filepath.Join(s.BackupDir, name), s.raw, 0o600); err != nil {
		return err
	}
	matches, _ := filepath.Glob(filepath.Join(s.BackupDir, base+".*.yaml"))
	sort.Strings(matches)
	for len(matches) > s.Backups {
		_ = os.Remove(matches[0])
		matches = matches[1:]
	}
	return nil
}

// Base names per-state-file data outside the repo: the file name plus a hash of its path.
func Base(statePath string) string { return backupBase(statePath) }

func backupBase(statePath string) string {
	return strings.TrimSuffix(filepath.Base(statePath), ".yaml") + "." + pathKey(statePath)
}

// MoveBackups renames the rolling backups of the state file at from so they belong to the state file at to.
func MoveBackups(dir, from, to string) (int, error) {
	oldBase, newBase := backupBase(from), backupBase(to)
	matches, err := filepath.Glob(filepath.Join(dir, oldBase+".*.yaml"))
	if err != nil {
		return 0, err
	}
	for i, m := range matches {
		if err := os.Rename(m, filepath.Join(dir, newBase+strings.TrimPrefix(filepath.Base(m), oldBase))); err != nil {
			return i, err
		}
	}
	return len(matches), nil
}

// WriteAtomic writes via a temp file, fsync and rename.
func WriteAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) //nolint:errcheck
	if _, err := f.Write(data); err != nil {
		f.Close() //nolint:errcheck
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close() //nolint:errcheck
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close() //nolint:errcheck
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// DataDirs are the per-state directories under the state dir that modules and the generation history keep.
var DataDirs = []string{"generations", "edits", "downloads"}

// MoveDataDirs renames the DataDirs of the state file at from so they belong to the state file at to.
func MoveDataDirs(stateDir, from, to string) error {
	for _, sub := range DataDirs {
		src, dst := filepath.Join(stateDir, sub, Base(from)), filepath.Join(stateDir, sub, Base(to))
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if _, err := os.Stat(dst); err == nil {
			return fmt.Errorf("%s already exists", dst)
		}
		if err := os.Rename(src, dst); err != nil {
			return err
		}
	}
	return nil
}
