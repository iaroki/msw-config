package files

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/pmezard/go-difflib/difflib"

	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/runner"
)

type liveFile struct {
	Exists  bool
	Link    bool
	Dir     bool
	Target  string
	Mode    uint32
	Owner   string
	Group   string
	Content []byte
}

func liveData(l *resource.Live) *liveFile {
	if l != nil {
		if lf, ok := l.Data.(*liveFile); ok && lf != nil {
			return lf
		}
	}
	return &liveFile{}
}

func (lf *liveFile) live(system, sensitive bool) *resource.Live {
	if !lf.Exists {
		return &resource.Live{Data: lf}
	}
	attrs := resource.Attrs{"exists": true}
	switch {
	case lf.Link:
		attrs["target"] = lf.Target
	case lf.Dir:
		attrs["type"] = "directory"
	default:
		attrs["mode"] = fmtMode(lf.Mode)
		if !sensitive {
			attrs["sha256"] = sha(lf.Content)
		}
	}
	if system {
		attrs["owner"], attrs["group"] = lf.Owner, lf.Group
	}
	return &resource.Live{Exists: true, Attrs: attrs, Data: lf}
}

// inspect falls back to sudo for system paths that are not readable.
func (m *Mod) inspect(ctx context.Context, rt *modules.Runtime, p string, system, content bool) (*liveFile, error) {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return &liveFile{}, nil
	case errors.Is(err, fs.ErrPermission) && system:
		return m.inspectSudo(ctx, rt, p, content)
	case err != nil:
		return nil, err
	}
	lf := &liveFile{Exists: true, Mode: unixMode(fi.Mode())}
	if system {
		lf.Owner, lf.Group = m.owners(fi)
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
			data, err = sudoOut(ctx, rt, "cat", p)
		}
		if err != nil {
			return nil, err
		}
		lf.Content = data
	}
	return lf, nil
}

func (m *Mod) inspectSudo(ctx context.Context, rt *modules.Runtime, p string, content bool) (*liveFile, error) {
	argv := []string{"stat", "-c", "%a:%U:%G:%F", p}
	if rt.Facts.OS == "darwin" {
		argv = []string{"stat", "-f", "%Mp%Lp:%Su:%Sg:%HT", p}
	}
	out, err := sudoOut(ctx, rt, argv...)
	if err != nil {
		var ee *runner.ExitError
		if errors.As(err, &ee) && strings.Contains(ee.Stderr, "No such file") {
			return &liveFile{}, nil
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
	lf := &liveFile{Exists: true, Mode: uint32(mode), Owner: f[1], Group: f[2]}
	switch strings.ToLower(f[3]) {
	case "symbolic link":
		lf.Link = true
		t, err := sudoOut(ctx, rt, "readlink", p)
		if err != nil {
			return nil, err
		}
		lf.Target = strings.TrimRight(string(t), "\n")
	case "directory":
		lf.Dir = true
	default:
		if content {
			if lf.Content, err = sudoOut(ctx, rt, "cat", p); err != nil {
				return nil, err
			}
		}
	}
	return lf, nil
}

func sudoOut(ctx context.Context, rt *modules.Runtime, argv ...string) ([]byte, error) {
	out, err := rt.Run.Run(ctx, runner.Cmd{Argv: argv, Sudo: true})
	return out.Stdout, err
}

func sudo(ctx context.Context, rt *modules.Runtime, argv ...string) error {
	_, err := rt.Run.Run(ctx, runner.Cmd{Argv: argv, Sudo: true, Mutates: true})
	return err
}

func (m *Mod) exists(ctx context.Context, rt *modules.Runtime, p string, system bool) (bool, error) {
	lf, err := m.inspect(ctx, rt, p, system, false)
	if err != nil {
		return false, err
	}
	return lf.Exists, nil
}

func (m *Mod) owners(fi fs.FileInfo) (string, string) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", ""
	}
	if m.users == nil {
		m.users, m.groups = map[uint32]string{}, map[uint32]string{}
	}
	uid, gid := uint32(st.Uid), uint32(st.Gid)
	if _, ok := m.users[uid]; !ok {
		name := strconv.FormatUint(uint64(uid), 10)
		if u, err := user.LookupId(name); err == nil {
			name = u.Username
		}
		m.users[uid] = name
	}
	if _, ok := m.groups[gid]; !ok {
		name := strconv.FormatUint(uint64(gid), 10)
		if g, err := user.LookupGroupId(name); err == nil {
			name = g.Name
		}
		m.groups[gid] = name
	}
	return m.users[uid], m.groups[gid]
}

func unixMode(m fs.FileMode) uint32 {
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

func fileMode(u uint32) fs.FileMode {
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

func (m *Mod) write(ctx context.Context, rt *modules.Runtime, c *resource.Change, d *Data, b *body) (string, error) {
	if rt.Opts.DryRun {
		return "", nil
	}
	live := liveData(c.Live)
	if d.Method == MethodSymlink {
		return writeLink(c, d, live)
	}
	sameContent := live.Exists && !live.Link && bytes.Equal(live.Content, b.data)
	takeover := c.State == nil && live.Exists && !sameContent
	if d.Scope == ScopeSystem {
		return m.writeSystem(ctx, rt, d, b, live, sameContent, takeover)
	}
	backup := ""
	if takeover {
		if err := backupUser(d.Path, live); err != nil {
			return "", err
		}
		backup = d.Dest + BackupSuffix
	}
	if sameContent {
		return backup, os.Chmod(d.Path, fileMode(d.mode()))
	}
	return backup, writeAtomic(d.Path, b.data, d.mode())
}

func (m *Mod) writeSystem(ctx context.Context, rt *modules.Runtime, d *Data, b *body, live *liveFile, sameContent, takeover bool) (string, error) {
	mode, owner, group := fmtMode(d.mode()), d.owner(), d.group(rt)
	backup := ""
	if takeover {
		if err := sudo(ctx, rt, "cp", "-a", d.Path, d.Path+BackupSuffix); err != nil {
			return "", err
		}
		backup = d.Dest + BackupSuffix
	}
	if sameContent {
		if live.Mode != d.mode() {
			if err := sudo(ctx, rt, "chmod", mode, d.Path); err != nil {
				return backup, err
			}
		}
		if live.Owner != owner || live.Group != group {
			if err := sudo(ctx, rt, "chown", owner+":"+group, d.Path); err != nil {
				return backup, err
			}
		}
		return backup, nil
	}
	dir, err := os.MkdirTemp("", "msw-files-")
	if err != nil {
		return backup, err
	}
	defer os.RemoveAll(dir) //nolint:errcheck
	tmp := filepath.Join(dir, "content")
	if err := os.WriteFile(tmp, b.data, 0o600); err != nil {
		return backup, err
	}
	argv := []string{"install", "-D", "-m", mode, "-o", owner, "-g", group, tmp, d.Path}
	if rt.Facts.OS == "darwin" {
		// BSD install has no -D.
		if err := sudo(ctx, rt, "mkdir", "-p", filepath.Dir(d.Path)); err != nil {
			return backup, err
		}
		argv = append(argv[:1], argv[2:]...)
	}
	return backup, sudo(ctx, rt, argv...)
}

// writeLink keeps what it replaces in the backup on takeover and on an overwritten local replacement.
func writeLink(c *resource.Change, d *Data, live *liveFile) (string, error) {
	backup := ""
	switch {
	case !live.Exists:
		if err := os.MkdirAll(filepath.Dir(d.Path), 0o755); err != nil {
			return "", err
		}
	case c.State == nil || c.Conflict:
		bp := d.Path + BackupSuffix
		_, err := os.Lstat(bp)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Rename(d.Path, bp); err != nil {
				return "", err
			}
			backup = d.Dest + BackupSuffix
		case live.Link || c.Conflict:
			if err := os.Remove(d.Path); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("%s exists and %s is taken; move one of them away", d.Dest, d.Dest+BackupSuffix)
		}
	default:
		if err := os.Remove(d.Path); err != nil {
			return "", err
		}
	}
	return backup, os.Symlink(d.linkTarget(), d.Path)
}

func backupUser(p string, live *liveFile) error {
	bp := p + BackupSuffix
	if live.Link {
		if _, err := os.Lstat(bp); err == nil {
			return fmt.Errorf("%s already exists", bp)
		}
		return os.Rename(p, bp)
	}
	src, err := os.Open(p)
	if err != nil {
		return err
	}
	defer src.Close() //nolint:errcheck
	dst, err := os.OpenFile(bp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close() //nolint:errcheck
		return err
	}
	if err := dst.Chmod(fileMode(live.Mode)); err != nil {
		dst.Close() //nolint:errcheck
		return err
	}
	return dst.Close()
}

func writeAtomic(p string, data []byte, mode uint32) error {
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
	if err := f.Chmod(fileMode(mode)); err != nil {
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

func (m *Mod) remove(ctx context.Context, rt *modules.Runtime, c *resource.Change) error {
	if rt.Opts.DryRun {
		return nil
	}
	st := c.State
	p := expandHome(rt, c.Addr.ID)
	system := isSystemState(st)
	if c.Label == labelRestore {
		bp := expandHome(rt, st.String("backup"))
		if system {
			return sudo(ctx, rt, "mv", "-f", bp, p)
		}
		return os.Rename(bp, p)
	}
	if st.String("method") == MethodSymlink {
		t, err := os.Readlink(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || t != st.String("target") {
			return fmt.Errorf("%s no longer points to %s; left in place", c.Addr.ID, st.String("target"))
		}
	}
	if system {
		return sudo(ctx, rt, "rm", "-f", p)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func lineCounts(a, b []byte) (add, del int) {
	sm := difflib.NewMatcher(difflib.SplitLines(string(a)), difflib.SplitLines(string(b)))
	for _, op := range sm.GetOpCodes() {
		switch op.Tag {
		case 'r':
			del += op.I2 - op.I1
			add += op.J2 - op.J1
		case 'd':
			del += op.I2 - op.I1
		case 'i':
			add += op.J2 - op.J1
		}
	}
	return add, del
}

func unified(rt *modules.Runtime, d *Data, b *body, live *liveFile) string {
	if d.Method == MethodSymlink {
		target := d.linkTarget()
		if live.Exists && live.Link && live.Target == target {
			return ""
		}
		return fmt.Sprintf("--- %s (live)\n+++ %s\n-%s\n+symlink -> %s\n", d.Dest, d.Key, liveDesc(live), target)
	}
	regular := live.Exists && !live.Link && !live.Dir
	if regular && bytes.Equal(live.Content, b.data) {
		if live.Mode != d.mode() {
			return "mode " + fmtMode(live.Mode) + " -> " + fmtMode(d.mode()) + "\n"
		}
		return ""
	}
	if b.sensitive && !rt.Opts.ShowSensitive {
		if b.mask != nil {
			return maskedDiff(d, b.mask, live)
		}
		return "content differs (sensitive)"
	}
	from := d.Dest + " (live)"
	var old []byte
	switch {
	case regular:
		old = live.Content
	case live.Exists:
		from = d.Dest + " (" + liveDesc(live) + ")"
	default:
		from = "/dev/null"
	}
	s, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(string(old)),
		B:        difflib.SplitLines(string(b.data)),
		FromFile: from,
		ToFile:   d.Key,
		Context:  3,
	})
	if err != nil {
		return err.Error()
	}
	return s
}
