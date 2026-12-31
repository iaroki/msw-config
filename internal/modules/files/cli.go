package files

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/resource"
)

var errNotManaged = errors.New("not a managed file in this spec")

// Diff returns a unified diff from the live file at dest to its desired content; empty means in sync.
func Diff(ctx context.Context, rt *modules.Runtime, dest string) (string, error) {
	m := New()
	d, err := m.find(rt, dest)
	if err != nil {
		return "", err
	}
	b := m.load(rt, d)
	if b.err != nil {
		return "", b.err
	}
	if b.unknown != nil {
		return "", fmt.Errorf("%s: cannot decrypt %s: %w", d.Dest, d.Key, b.unknown)
	}
	lf, err := m.fs.Inspect(ctx, rt, d.Path, d.Scope == ScopeSystem, true)
	if err != nil {
		return "", err
	}
	return unified(rt, d, b, lf), nil
}

// Pull copies the live file at dest back over its source in the repo and returns the source path.
func Pull(ctx context.Context, rt *modules.Runtime, dest string) (string, error) {
	m := New()
	d, err := m.find(rt, dest)
	if err != nil {
		return "", err
	}
	if err := pullable(rt, d); err != nil {
		return "", err
	}
	lf, err := m.fs.Inspect(ctx, rt, d.Path, d.Scope == ScopeSystem, true)
	if err != nil {
		return "", err
	}
	if !lf.Exists || lf.Link || lf.Dir {
		return "", fmt.Errorf("%s is %s, not a regular file", d.Dest, liveDesc(lf))
	}
	if rt.Opts.DryRun {
		return d.Source, nil
	}
	return d.Source, pull(d, lf.Content)
}

// pullable explains why a live file cannot be copied back over its source; nil means it can.
func pullable(rt *modules.Runtime, d *Data) error {
	switch {
	case d.Entry.Content != "":
		return fmt.Errorf("%s has inline content; edit the spec instead", d.Dest)
	case d.Method != MethodCopy:
		return fmt.Errorf("%s uses method %s; only copy files can be pulled", d.Dest, d.Method)
	case d.Remote:
		return fmt.Errorf("%s comes from the remote source %s and cannot be pulled", d.Dest, d.Key)
	}
	raw, err := os.ReadFile(d.Source)
	if err != nil {
		return err
	}
	if d.Entry.Sensitive || isSops(rt, d, raw) {
		return fmt.Errorf("%s comes from the SOPS file %s; change it with msw secret edit", d.Dest, d.Key)
	}
	return nil
}

// pull writes live content over the source, keeping the source's mode.
func pull(d *Data, content []byte) error {
	fi, err := os.Stat(d.Source)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(d.Source, content, fsx.UnixMode(fi.Mode()))
}

func (m *Mod) find(rt *modules.Runtime, dest string) (*Data, error) {
	if _, err := m.Desired(rt); err != nil {
		return nil, err
	}
	id := strings.TrimPrefix(dest, Module+":")
	if d := m.desired[addr(fsx.CleanDest(id))]; d != nil {
		return d, nil
	}
	p := fsx.ExpandHome(rt, id)
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	keys := make([]resource.Address, 0, len(m.desired))
	for a := range m.desired {
		keys = append(keys, a)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].ID < keys[j].ID })
	for _, a := range keys {
		if d := m.desired[a]; filepath.Clean(d.Path) == p {
			return d, nil
		}
	}
	return nil, fmt.Errorf("%s: %w", dest, errNotManaged)
}
