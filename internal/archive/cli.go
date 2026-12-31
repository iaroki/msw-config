package archive

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

func (x *extractor) cli(r io.Reader) error {
	f, err := os.CreateTemp("", "msw-archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return wrap(err)
	}
	bin := cmp.Or(x.opts.Tar, "tar")
	if err := x.list(bin, f.Name()); err != nil {
		return err
	}
	if x.opts.MaxBytes > 0 {
		w := &countWriter{max: x.opts.MaxBytes}
		err := runTar(bin, w, "-xOf", f.Name())
		if w.n > w.max {
			return x.tooLarge()
		}
		if err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp(filepath.Dir(filepath.Clean(x.dst)), ".archive-")
	if err != nil {
		return err
	}
	defer removeAll(tmp)
	if err := runTar(bin, nil, "-xf", f.Name(), "-C", tmp, "--no-same-owner"); err != nil {
		return err
	}
	// A ./ entry can give tmp itself the archive's mode.
	if err := os.Chmod(tmp, 0o700); err != nil {
		return err
	}
	root, err := x.cliRoot(tmp)
	if err != nil {
		return err
	}
	if err := x.checkTree(root); err != nil {
		return err
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if err := os.Rename(filepath.Join(root, e.Name()), filepath.Join(x.dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (x *extractor) list(bin, file string) error {
	cmd, stderr := tarCmd(bin, "-tf", file)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	var bad error
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 1<<20)
	for bad == nil && sc.Scan() {
		if bad = x.count(); bad == nil {
			_, bad = x.name(sc.Text())
		}
	}
	if bad == nil {
		bad = sc.Err()
	}
	if bad != nil {
		_ = cmd.Process.Kill()
	}
	werr := cmd.Wait()
	switch {
	case bad != nil:
		return bad
	case werr != nil:
		return tarErr(bin, werr, stderr)
	case !x.seen:
		return errors.New("archive: empty")
	}
	return nil
}

func (x *extractor) cliRoot(tmp string) (string, error) {
	if !x.opts.StripTop {
		return tmp, nil
	}
	ents, err := os.ReadDir(tmp)
	if err != nil {
		return "", err
	}
	switch {
	case len(ents) == 0:
		return "", errors.New("archive: empty")
	case len(ents) > 1:
		return "", fmt.Errorf("archive: more than one top-level directory (%q, %q)", ents[0].Name(), ents[1].Name())
	case !ents[0].IsDir():
		return "", fmt.Errorf("archive: %q is not inside a top-level directory", ents[0].Name())
	}
	return filepath.Join(tmp, ents[0].Name()), nil
}

func (x *extractor) checkTree(root string) error {
	var links []string
	var files int
	var size int64
	type inode struct {
		name        string
		seen, links uint64
	}
	inodes := map[uint64]*inode{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			if err := os.Chmod(p, info.Mode().Perm()|0o700); err != nil {
				return err
			}
		}
		if p == root {
			return nil
		}
		files++
		if x.opts.MaxFiles > 0 && files > x.opts.MaxFiles {
			return fmt.Errorf("archive: more than %d entries", x.opts.MaxFiles)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch m := info.Mode(); {
		case m&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if filepath.IsAbs(target) {
				return fmt.Errorf("archive: symlink %s has an absolute target %q", rel, target)
			}
			if r := path.Join(path.Dir(rel), filepath.ToSlash(target)); r == ".." || strings.HasPrefix(r, "../") {
				return fmt.Errorf("archive: symlink %s points outside the destination (%q)", rel, target)
			}
			links = append(links, rel)
		case m.IsDir():
		case m.IsRegular():
			size += info.Size()
			if x.opts.MaxBytes > 0 && size > x.opts.MaxBytes {
				return x.tooLarge()
			}
			if m&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 || m.Perm()&0o600 != 0o600 {
				if err := os.Chmod(p, m.Perm()|0o600); err != nil {
					return err
				}
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
				in := inodes[st.Ino]
				if in == nil {
					in = &inode{name: rel, links: uint64(st.Nlink)}
					inodes[st.Ino] = in
				}
				in.seen++
			}
		default:
			return fmt.Errorf("archive: device or special file %s", rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, in := range inodes {
		if in.seen < in.links {
			return fmt.Errorf("archive: hard link %s points outside the destination", in.name)
		}
	}
	return checkLinks(root, links)
}

func tarCmd(bin string, args ...string) (*exec.Cmd, *headBuf) {
	cmd := exec.Command(bin, args...)
	// Only GNU tar reads TAR_OPTIONS: this drops user flags such as -P and defers read-only dir modes to the end.
	cmd.Env = append(os.Environ(), "TAR_OPTIONS=--delay-directory-restore")
	stderr := &headBuf{max: 4096}
	cmd.Stderr = stderr
	return cmd, stderr
}

func runTar(bin string, stdout io.Writer, args ...string) error {
	cmd, stderr := tarCmd(bin, args...)
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
		return tarErr(bin, err, stderr)
	}
	return nil
}

func tarErr(bin string, err error, stderr *headBuf) error {
	if msg := strings.TrimSpace(string(stderr.b)); msg != "" {
		return fmt.Errorf("archive: %s: %w: %s", bin, err, strings.ReplaceAll(msg, "\n", "; "))
	}
	return fmt.Errorf("archive: %s: %w", bin, err)
}

func removeAll(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

type headBuf struct {
	b   []byte
	max int
}

func (h *headBuf) Write(p []byte) (int, error) {
	if room := h.max - len(h.b); room > 0 {
		h.b = append(h.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

type countWriter struct {
	n, max int64
}

var errLimit = errors.New("limit reached")

func (w *countWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	if w.n > w.max {
		return 0, errLimit
	}
	return len(p), nil
}
