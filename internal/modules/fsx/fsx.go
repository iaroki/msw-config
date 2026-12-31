// Package fsx holds filesystem primitives shared by modules that read and write user and system files.
package fsx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"msw/internal/modules"
	"msw/internal/runner"
)

// File is what a path holds on the live system.
type File struct {
	Exists  bool
	Link    bool
	Dir     bool
	Target  string
	Mode    uint32
	Owner   string
	Group   string
	Content []byte
}

// Inspector reads files, falling back to sudo for system paths, and caches uid and gid names.
type Inspector struct {
	users  map[uint32]string
	groups map[uint32]string
}

// Inspect falls back to sudo for system paths that are not readable.
func (in *Inspector) Inspect(ctx context.Context, rt *modules.Runtime, p string, system, content bool) (*File, error) {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return &File{}, nil
	case errors.Is(err, fs.ErrPermission) && system:
		return inspectSudo(ctx, rt, p, content)
	case err != nil:
		return nil, err
	}
	lf := &File{Exists: true, Mode: UnixMode(fi.Mode())}
	if system {
		lf.Owner, lf.Group = in.Owners(fi)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		lf.Link = true
		if lf.Target, err = os.Readlink(p); err != nil {
			return nil, err
		}
	case fi.IsDir():
		lf.Dir = true
	case content:
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrPermission) && system {
			data, err = SudoOut(ctx, rt, "cat", p)
		}
		if err != nil {
			return nil, err
		}
		lf.Content = data
	}
	return lf, nil
}

func inspectSudo(ctx context.Context, rt *modules.Runtime, p string, content bool) (*File, error) {
	argv := []string{"stat", "-c", "%a:%U:%G:%F", p}
	if rt.Facts.OS == "darwin" {
		argv = []string{"stat", "-f", "%Mp%Lp:%Su:%Sg:%HT", p}
	}
	out, err := SudoOut(ctx, rt, argv...)
	if err != nil {
		var ee *runner.ExitError
		if errors.As(err, &ee) && strings.Contains(ee.Stderr, "No such file") {
			return &File{}, nil
		}
		return nil, err
	}
	f := strings.SplitN(strings.TrimSpace(string(out)), ":", 4)
	if len(f) != 4 {
		return nil, fmt.Errorf("stat %s: unexpected output %q", p, out)
	}
	mode, err := strconv.ParseUint(f[0], 8, 32)
	if err != nil {
		return nil, fmt.Errorf("stat %s: bad mode %q", p, f[0])
	}
	lf := &File{Exists: true, Mode: uint32(mode), Owner: f[1], Group: f[2]}
	switch strings.ToLower(f[3]) {
	case "symbolic link":
		lf.Link = true
		t, err := SudoOut(ctx, rt, "readlink", p)
		if err != nil {
			return nil, err
		}
		lf.Target = strings.TrimRight(string(t), "\n")
	case "directory":
		lf.Dir = true
	default:
		if content {
			if lf.Content, err = SudoOut(ctx, rt, "cat", p); err != nil {
				return nil, err
			}
		}
	}
	return lf, nil
}

// Owners names the owner and group of fi.
func (in *Inspector) Owners(fi fs.FileInfo) (string, string) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", ""
	}
	if in.users == nil {
		in.users, in.groups = map[uint32]string{}, map[uint32]string{}
	}
	uid, gid := uint32(st.Uid), uint32(st.Gid)
	if _, ok := in.users[uid]; !ok {
		name := strconv.FormatUint(uint64(uid), 10)
		if u, err := user.LookupId(name); err == nil {
			name = u.Username
		}
		in.users[uid] = name
	}
	if _, ok := in.groups[gid]; !ok {
		name := strconv.FormatUint(uint64(gid), 10)
		if g, err := user.LookupGroupId(name); err == nil {
			name = g.Name
		}
		in.groups[gid] = name
	}
	return in.users[uid], in.groups[gid]
}

// SudoOut runs a read-only command as root.
func SudoOut(ctx context.Context, rt *modules.Runtime, argv ...string) ([]byte, error) {
	out, err := rt.Run.Run(ctx, runner.Cmd{Argv: argv, Sudo: true})
	return out.Stdout, err
}

// Sudo runs a mutating command as root.
func Sudo(ctx context.Context, rt *modules.Runtime, argv ...string) error {
	_, err := rt.Run.Run(ctx, runner.Cmd{Argv: argv, Sudo: true, Mutates: true})
	return err
}

// WriteSystem installs data at p as root with the given mode and owner, creating parent dirs.
func WriteSystem(ctx context.Context, rt *modules.Runtime, p string, data []byte, mode uint32, owner, group string) error {
	dir, err := os.MkdirTemp("", "msw-files-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir) //nolint:errcheck
	tmp := filepath.Join(dir, "content")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	argv := []string{"install", "-D", "-m", FmtMode(mode), "-o", owner, "-g", group, tmp, p}
	if rt.Facts.OS == "darwin" {
		// BSD install has no -D.
		if err := Sudo(ctx, rt, "mkdir", "-p", filepath.Dir(p)); err != nil {
			return err
		}
		argv = append(argv[:1], argv[2:]...)
	}
	return Sudo(ctx, rt, argv...)
}

// WriteAtomic replaces p through a temp file in the same directory.
func WriteAtomic(p string, data []byte, mode uint32) error {
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(p)+".msw-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) //nolint:errcheck
	if _, err := f.Write(data); err != nil {
		f.Close() //nolint:errcheck
		return err
	}
	if err := f.Chmod(FileMode(mode)); err != nil {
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
	return os.Rename(tmp, p)
}

// DefaultGroup is the group of system files msw writes without an explicit group.
func DefaultGroup(rt *modules.Runtime) string {
	if rt.Facts.OS == "darwin" {
		return "wheel"
	}
	return "root"
}

// IsUserDest reports whether dest is written relative to home.
func IsUserDest(dest string) bool { return dest == "~" || strings.HasPrefix(dest, "~/") }

// CleanDest normalizes a dest as written in a spec, keeping a leading ~.
func CleanDest(dest string) string {
	if IsUserDest(dest) {
		return "~" + path.Clean("/"+strings.TrimPrefix(dest, "~"))
	}
	return path.Clean(dest)
}

// ExpandHome turns a ~ dest into an absolute path.
func ExpandHome(rt *modules.Runtime, dest string) string {
	if IsUserDest(dest) {
		home := rt.Facts.Home
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		return filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(dest, "~")))
	}
	return filepath.FromSlash(dest)
}

// FmtMode renders a mode as four octal digits.
func FmtMode(m uint32) string { return fmt.Sprintf("%04o", m) }

// ParseMode reads an octal mode string.
func ParseMode(s string) (uint32, bool) {
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil || v > 0o7777 {
		return 0, false
	}
	return uint32(v), true
}

// SHA is the hex sha256 of b.
func SHA(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// UnixMode converts a Go file mode to unix permission bits.
func UnixMode(m fs.FileMode) uint32 {
	u := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		u |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		u |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		u |= 0o1000
	}
	return u
}

// FileMode converts unix permission bits to a Go file mode.
func FileMode(u uint32) fs.FileMode {
	m := fs.FileMode(u & 0o777)
	if u&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if u&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if u&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}
