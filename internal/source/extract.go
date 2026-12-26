package source

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type limits struct {
	maxBytes int64
	maxFiles int
}

var errTooLarge = errors.New("archive exceeds the size limit")

type limitedReader struct {
	r io.Reader
	n int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, errTooLarge
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

type extractor struct {
	dst     string
	lim     limits
	top     string
	files   int
	bytes   int64
	regular map[string]bool
	links   []string
}

func extractTarGz(src io.Reader, dst string, lim limits) error {
	zr, err := gzip.NewReader(&limitedReader{r: src, n: lim.maxBytes})
	if err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	x := &extractor{dst: dst, lim: lim, regular: map[string]bool{}}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		if err := x.entry(hdr, tr); err != nil {
			return err
		}
	}
	if x.top == "" {
		return errors.New("archive: empty")
	}
	return checkLinks(dst, x.links)
}

func (x *extractor) name(raw string) (string, error) {
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("archive: absolute path %q", raw)
	}
	var parts []string
	for p := range strings.SplitSeq(raw, "/") {
		switch p {
		case "", ".":
		case "..":
			return "", fmt.Errorf("archive: path %q contains ..", raw)
		default:
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	if x.top == "" {
		x.top = parts[0]
	} else if parts[0] != x.top {
		return "", fmt.Errorf("archive: more than one top-level directory (%q, %q)", x.top, parts[0])
	}
	return strings.Join(parts[1:], "/"), nil
}

func (x *extractor) entry(hdr *tar.Header, tr io.Reader) error {
	if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
		return nil
	}
	x.files++
	if x.files > x.lim.maxFiles {
		return fmt.Errorf("archive: more than %d entries", x.lim.maxFiles)
	}
	name, err := x.name(hdr.Name)
	if err != nil {
		return err
	}
	if name == "" {
		if hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("archive: %q is not inside a top-level directory", hdr.Name)
		}
		return nil
	}
	target := filepath.Join(x.dst, filepath.FromSlash(name))
	if err := mkParents(x.dst, name); err != nil {
		return err
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		st, err := os.Lstat(target)
		if err == nil {
			if !st.IsDir() {
				return fmt.Errorf("archive: %s exists and is not a directory", name)
			}
			return nil
		}
		return os.Mkdir(target, 0o755)
	case tar.TypeReg:
		x.regular[name] = true
		return x.write(name, target, tr, hdr.Size, hdr.Mode)
	case tar.TypeLink:
		src, err := x.name(hdr.Linkname)
		if err != nil {
			return err
		}
		if !x.regular[src] {
			return fmt.Errorf("archive: hard link %s points to %q, which is not a regular file in the archive", name, hdr.Linkname)
		}
		f, err := os.Open(filepath.Join(x.dst, filepath.FromSlash(src)))
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		x.regular[name] = true
		return x.write(name, target, f, st.Size(), int64(st.Mode().Perm()))
	case tar.TypeSymlink:
		t := hdr.Linkname
		if t == "" || path.IsAbs(t) || strings.HasPrefix(t, `\`) {
			return fmt.Errorf("archive: symlink %s has an absolute target %q", name, t)
		}
		if rel := path.Join(path.Dir(name), t); rel == ".." || strings.HasPrefix(rel, "../") {
			return fmt.Errorf("archive: symlink %s points outside the snapshot (%q)", name, t)
		}
		x.links = append(x.links, name)
		return os.Symlink(t, target)
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		return fmt.Errorf("archive: device or special file %s", name)
	}
	return fmt.Errorf("archive: unsupported entry type %q for %s", hdr.Typeflag, name)
}

func (x *extractor) write(name, target string, src io.Reader, size, mode int64) error {
	x.bytes += size
	if size < 0 || x.bytes > x.lim.maxBytes {
		return fmt.Errorf("%w (%d bytes)", errTooLarge, x.lim.maxBytes)
	}
	perm := os.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("archive: duplicate entry %s", name)
		}
		return err
	}
	n, err := io.Copy(f, io.LimitReader(src, size))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("archive: %s is truncated", name)
	}
	return nil
}

func mkParents(root, name string) error {
	cur := root
	dir := path.Dir(name)
	if dir == "." {
		return nil
	}
	for p := range strings.SplitSeq(dir, "/") {
		cur = filepath.Join(cur, p)
		st, err := os.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case st.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("archive: %s is inside the symlink %s", name, p)
		case !st.IsDir():
			return fmt.Errorf("archive: %s is inside the file %s", name, p)
		}
	}
	return nil
}

// The lexical check misses links whose target passes through another link, e.g. a/l -> .. then s -> a/l/../x.
func checkLinks(root string, links []string) error {
	if len(links) == 0 {
		return nil
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	for _, l := range links {
		real, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(l)))
		if err != nil {
			continue
		}
		if real != realRoot && !strings.HasPrefix(real, realRoot+string(filepath.Separator)) {
			return fmt.Errorf("archive: symlink %s points outside the snapshot", l)
		}
	}
	return nil
}

func checkTree(root string, lim limits) error {
	var links []string
	var files int
	var size int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		files++
		if files > lim.maxFiles {
			return fmt.Errorf("repository has more than %d entries", lim.maxFiles)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch t := d.Type(); {
		case t&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if filepath.IsAbs(target) {
				return fmt.Errorf("symlink %s has an absolute target %q", rel, target)
			}
			if r := path.Join(path.Dir(rel), filepath.ToSlash(target)); r == ".." || strings.HasPrefix(r, "../") {
				return fmt.Errorf("symlink %s points outside the snapshot (%q)", rel, target)
			}
			links = append(links, rel)
		case t.IsDir():
		case t.IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			size += info.Size()
			if size > lim.maxBytes {
				return fmt.Errorf("repository exceeds the size limit (%d bytes)", lim.maxBytes)
			}
		default:
			return fmt.Errorf("special file %s", rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return checkLinks(root, links)
}
