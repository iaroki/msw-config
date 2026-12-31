package downloads

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"msw/internal/modules"
	"msw/internal/modules/fsx"
)

// writer puts files in place: directly in user scope, through sudo for system paths.
type writer struct {
	rt     *modules.Runtime
	ctx    context.Context
	system bool
}

func (w *writer) write(p string, data []byte, mode uint32) error {
	if w.system {
		return fsx.WriteSystem(w.ctx, w.rt, p, data, mode, "root", fsx.DefaultGroup(w.rt))
	}
	return fsx.WriteAtomic(p, data, mode)
}

// mkdirs creates missing parents of p and returns the ones it created, outermost first.
func (w *writer) mkdirs(p string) ([]string, error) {
	var missing []string
	for d := p; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil || filepath.Dir(d) == d {
			break
		}
		missing = append([]string{d}, missing...)
	}
	if len(missing) == 0 {
		return nil, nil
	}
	if w.system {
		return missing, fsx.Sudo(w.ctx, w.rt, "mkdir", "-p", p)
	}
	return missing, os.MkdirAll(p, 0o755)
}

func (w *writer) remove(p string) error {
	if w.system {
		return fsx.Sudo(w.ctx, w.rt, "rm", "-f", p)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (w *writer) rmdir(p string) {
	if w.system {
		_ = fsx.Sudo(w.ctx, w.rt, "rmdir", p)
		return
	}
	_ = os.Remove(p)
}

func (w *writer) move(from, to string) error {
	if w.system {
		return fsx.Sudo(w.ctx, w.rt, "mv", "-f", from, to)
	}
	return os.Rename(from, to)
}

// link points p at target, replacing only an existing symlink.
func (w *writer) link(target, p string) error {
	if fi, err := os.Lstat(p); err == nil {
		if fi.Mode()&fs.ModeSymlink == 0 {
			return &os.PathError{Op: "link", Path: p, Err: errors.New("exists and is not a symlink")}
		}
		if cur, _ := os.Readlink(p); cur == target {
			return nil
		}
		if err := w.unlink(p); err != nil {
			return err
		}
	}
	if w.system {
		return fsx.Sudo(w.ctx, w.rt, "ln", "-s", target, p)
	}
	return os.Symlink(target, p)
}

func (w *writer) unlink(p string) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return nil
	}
	return w.remove(p)
}
