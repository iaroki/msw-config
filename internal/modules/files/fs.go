package files

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/pmezard/go-difflib/difflib"

	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/resource"
)

type liveFile = fsx.File

func liveData(l *resource.Live) *liveFile {
	if l != nil {
		if lf, ok := l.Data.(*liveFile); ok && lf != nil {
			return lf
		}
	}
	return &liveFile{}
}

func liveOf(lf *liveFile, system, sensitive bool) *resource.Live {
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
		attrs["mode"] = fsx.FmtMode(lf.Mode)
		if !sensitive {
			attrs["sha256"] = fsx.SHA(lf.Content)
		}
	}
	if system {
		attrs["owner"], attrs["group"] = lf.Owner, lf.Group
	}
	return &resource.Live{Exists: true, Attrs: attrs, Data: lf}
}

func (m *Mod) exists(ctx context.Context, rt *modules.Runtime, p string, system bool) (bool, error) {
	lf, err := m.fs.Inspect(ctx, rt, p, system, false)
	if err != nil {
		return false, err
	}
	return lf.Exists, nil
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
		return backup, os.Chmod(d.Path, fsx.FileMode(d.mode()))
	}
	return backup, fsx.WriteAtomic(d.Path, b.data, d.mode())
}

func (m *Mod) writeSystem(ctx context.Context, rt *modules.Runtime, d *Data, b *body, live *liveFile, sameContent, takeover bool) (string, error) {
	mode, owner, group := fsx.FmtMode(d.mode()), d.owner(), d.group(rt)
	backup := ""
	if takeover {
		if err := fsx.Sudo(ctx, rt, "cp", "-a", d.Path, d.Path+BackupSuffix); err != nil {
			return "", err
		}
		backup = d.Dest + BackupSuffix
	}
	if sameContent {
		if live.Mode != d.mode() {
			if err := fsx.Sudo(ctx, rt, "chmod", mode, d.Path); err != nil {
				return backup, err
			}
		}
		if live.Owner != owner || live.Group != group {
			if err := fsx.Sudo(ctx, rt, "chown", owner+":"+group, d.Path); err != nil {
				return backup, err
			}
		}
		return backup, nil
	}
	return backup, fsx.WriteSystem(ctx, rt, d.Path, b.data, d.mode(), owner, group)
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
	if err := dst.Chmod(fsx.FileMode(live.Mode)); err != nil {
		dst.Close() //nolint:errcheck
		return err
	}
	return dst.Close()
}

func (m *Mod) remove(ctx context.Context, rt *modules.Runtime, c *resource.Change) error {
	if rt.Opts.DryRun {
		return nil
	}
	st := c.State
	p := fsx.ExpandHome(rt, c.Addr.ID)
	system := isSystemState(st)
	if c.Label == labelRestore {
		bp := fsx.ExpandHome(rt, st.String("backup"))
		if system {
			return fsx.Sudo(ctx, rt, "mv", "-f", bp, p)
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
		return fsx.Sudo(ctx, rt, "rm", "-f", p)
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
			return "mode " + fsx.FmtMode(live.Mode) + " -> " + fsx.FmtMode(d.mode()) + "\n"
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
