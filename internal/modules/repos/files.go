package repos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"msw/internal/modules"
	"msw/internal/runner"
)

// managed is a file the module renders and installs as root.
type managed struct {
	path    string
	mode    os.FileMode
	content []byte
	// sensitive files are recorded in state by HMAC only.
	sensitive bool
	// stateKey names the state attribute holding the file's digest, if any.
	stateKey string
}

// digest is the value recorded under stateKey: sha256 for plain files, HMAC for sensitive ones.
func (f *managed) digest(rt *modules.Runtime) (string, bool) {
	if f.sensitive {
		return hmacOf(rt, f.content)
	}
	return sha256Hex(f.content), true
}

type liveFile struct {
	exists   bool
	readable bool
	mode     os.FileMode
	size     int64
	content  []byte
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func hmacOf(rt *modules.Runtime, b []byte) (string, bool) {
	if rt.Secrets == nil {
		return "", false
	}
	return rt.Secrets.HMAC(b)
}

func (m *Mod) path(p string) string {
	if m.Root == "" {
		return p
	}
	return filepath.Join(m.Root, p)
}

func (m *Mod) read(p string) (liveFile, error) {
	st, err := os.Stat(m.path(p))
	if errors.Is(err, fs.ErrNotExist) {
		return liveFile{}, nil
	}
	if err != nil {
		return liveFile{}, err
	}
	lf := liveFile{exists: true, mode: st.Mode().Perm(), size: st.Size()}
	readFile := os.ReadFile
	if m.readFile != nil {
		readFile = m.readFile
	}
	data, err := readFile(m.path(p))
	switch {
	case err == nil:
		lf.readable, lf.content = true, data
	case errors.Is(err, fs.ErrPermission):
	default:
		return liveFile{}, err
	}
	return lf, nil
}

// matches compares a desired file with the live one. Unreadable files (root-only 0600) are
// compared by size plus the digest recorded in state; without an HMAC key a sensitive file
// can only be compared by size.
func (m *Mod) matches(rt *modules.Runtime, f *managed, lf liveFile, recorded string) bool {
	if !lf.exists || lf.mode != f.mode {
		return false
	}
	if lf.readable {
		return bytes.Equal(lf.content, f.content)
	}
	if lf.size != int64(len(f.content)) {
		return false
	}
	d, ok := f.digest(rt)
	return !ok || d == recorded
}

// write renders content into a private temp file and installs it as root.
func (m *Mod) write(ctx context.Context, rt *modules.Runtime, f *managed) error {
	tmp, cleanup, err := tempFile(filepath.Base(f.path), f.content)
	if err != nil {
		return err
	}
	defer cleanup()
	argv := []string{"install", "-D", "-m", fmt.Sprintf("%04o", f.mode), "-o", "root", "-g", "root", tmp, m.path(f.path)}
	_, err = rt.Cmd(ctx, runner.Cmd{Argv: argv, Sudo: true, Mutates: true})
	return err
}

func (m *Mod) remove(ctx context.Context, rt *modules.Runtime, paths ...string) error {
	if len(paths) == 0 {
		return nil
	}
	argv := []string{"rm", "-f"}
	for _, p := range paths {
		argv = append(argv, m.path(p))
	}
	_, err := rt.Cmd(ctx, runner.Cmd{Argv: argv, Sudo: true, Mutates: true})
	return err
}

// tempFile writes content to a 0600 file in a fresh 0700 directory.
func tempFile(name string, content []byte) (string, func(), error) {
	dir, err := os.MkdirTemp("", "msw-repos-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	return p, cleanup, nil
}
