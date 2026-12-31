// Package archive unpacks downloaded archives and single files into a directory, rejecting entries that
// would land outside it, special files, and archives over the size or entry limits.
package archive

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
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

// Options controls Extract.
type Options struct {
	StripTop bool   // require a single top-level dir and strip it; ignored for single files
	MaxBytes int64  // total uncompressed bytes; 0 = no limit
	MaxFiles int    // entries; 0 = no limit
	Tar      string // tar binary for xz/zstd; "" means "tar" from PATH
}

// ErrTooLarge is wrapped by every error about MaxBytes.
var ErrTooLarge = errors.New("archive exceeds the size limit")

var formats = []struct {
	name     string
	suffixes []string
}{
	{"tar.gz", []string{".tar.gz", ".tgz"}},
	{"tar.bz2", []string{".tar.bz2", ".tbz2", ".tbz"}},
	{"tar.xz", []string{".tar.xz", ".txz"}},
	{"tar.zst", []string{".tar.zst", ".tzst"}},
	{"tar", []string{".tar"}},
	{"zip", []string{".zip"}},
	{"gz", []string{".gz"}},
}

// Format reports the detected format for a name: "tar.gz","tar.bz2","tar.xz","tar.zst","tar","zip","gz","raw".
func Format(name string) string {
	n := strings.ToLower(name)
	for _, f := range formats {
		for _, s := range f.suffixes {
			if strings.HasSuffix(n, s) {
				return f.name
			}
		}
	}
	return "raw"
}

// Extract unpacks r into dst (which must exist and be empty or not exist). name is the asset file name, used
// for format detection by suffix; content sniffing is the fallback. On error dst may hold partial output.
func Extract(r io.Reader, name, dst string, opts Options) error {
	if err := prepare(dst); err != nil {
		return err
	}
	if opts.MaxBytes > 0 {
		r = &limitedReader{r: r, n: opts.MaxBytes, max: opts.MaxBytes}
	}
	br := bufio.NewReader(r)
	format := Format(name)
	if format == "raw" {
		format = sniff(br)
	}
	x := &extractor{dst: dst, opts: opts, regular: map[string]bool{}}
	switch format {
	case "tar.gz", "gz":
		zr, err := gzip.NewReader(br)
		if err != nil {
			return wrap(err)
		}
		defer zr.Close()
		if format == "tar.gz" {
			return x.tar(zr)
		}
		return x.tarOrFile(zr, trimSuffixFold(name, ".gz"))
	case "tar.bz2":
		return x.tar(bzip2.NewReader(br))
	case "bz2":
		return x.tarOrFile(bzip2.NewReader(br), trimSuffixFold(name, ".bz2"))
	case "tar":
		return x.tar(br)
	case "zip":
		return x.zip(br)
	case "tar.xz", "tar.zst":
		return x.cli(br)
	}
	return x.single(name, br)
}

func prepare(dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	ents, err := os.ReadDir(dst)
	if err != nil {
		return err
	}
	if len(ents) > 0 {
		return fmt.Errorf("archive: destination %s is not empty", dst)
	}
	return nil
}

func sniff(br *bufio.Reader) string {
	b, _ := br.Peek(262)
	switch {
	case bytes.HasPrefix(b, []byte{0x1f, 0x8b}):
		return "gz"
	case bytes.HasPrefix(b, []byte("BZh")):
		return "bz2"
	case bytes.HasPrefix(b, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		return "tar.xz"
	case bytes.HasPrefix(b, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return "tar.zst"
	case bytes.HasPrefix(b, []byte("PK\x03\x04")):
		return "zip"
	case isTar(b):
		return "tar"
	}
	return "raw"
}

func isTar(b []byte) bool {
	return len(b) >= 262 && string(b[257:262]) == "ustar"
}

func trimSuffixFold(name, suffix string) string {
	if strings.HasSuffix(strings.ToLower(name), suffix) {
		return name[:len(name)-len(suffix)]
	}
	return name
}

func wrap(err error) error {
	if errors.Is(err, ErrTooLarge) {
		return err
	}
	return fmt.Errorf("archive: %w", err)
}

type limitedReader struct {
	r      io.Reader
	n, max int64
	err    error
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		if l.err == nil {
			var one [1]byte
			if _, err := io.ReadFull(l.r, one[:]); err != nil {
				return 0, err
			}
			l.err = fmt.Errorf("%w (%d bytes)", ErrTooLarge, l.max)
		}
		return 0, l.err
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
	opts    Options
	top     string
	seen    bool
	files   int
	bytes   int64
	regular map[string]bool
	links   []string
}

func (x *extractor) tooLarge() error {
	return fmt.Errorf("%w (%d bytes)", ErrTooLarge, x.opts.MaxBytes)
}

func (x *extractor) count() error {
	x.files++
	if x.opts.MaxFiles > 0 && x.files > x.opts.MaxFiles {
		return fmt.Errorf("archive: more than %d entries", x.opts.MaxFiles)
	}
	return nil
}

func (x *extractor) finish() error {
	if !x.seen {
		return errors.New("archive: empty")
	}
	return checkLinks(x.dst, x.links)
}

func (x *extractor) tarOrFile(r io.Reader, name string) error {
	br := bufio.NewReader(r)
	if b, _ := br.Peek(262); isTar(b) {
		return x.tar(br)
	}
	return x.single(name, br)
}

func (x *extractor) single(name string, r io.Reader) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("archive: invalid file name %q", name)
	}
	f, err := os.OpenFile(filepath.Join(x.dst, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if x.opts.MaxBytes > 0 {
		r = io.LimitReader(r, x.opts.MaxBytes+1)
	}
	n, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return wrap(err)
	}
	if x.opts.MaxBytes > 0 && n > x.opts.MaxBytes {
		return x.tooLarge()
	}
	return nil
}

func (x *extractor) tar(r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		// With GODEBUG=tarinsecurepath=0 the header still comes back and the checks below report it.
		if err != nil && !errors.Is(err, tar.ErrInsecurePath) {
			return wrap(err)
		}
		if err := x.entry(hdr, tr); err != nil {
			return err
		}
	}
	return x.finish()
}

func (x *extractor) zip(r io.Reader) error {
	f, err := os.CreateTemp("", "msw-archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	n, err := io.Copy(f, r)
	if err != nil {
		return wrap(err)
	}
	zr, err := zip.NewReader(f, n)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return wrap(err)
	}
	for _, zf := range zr.File {
		if err := x.zipEntry(zf); err != nil {
			return err
		}
	}
	return x.finish()
}

func (x *extractor) zipEntry(zf *zip.File) error {
	m := zf.Mode()
	hdr := &tar.Header{Name: zf.Name, Mode: int64(m.Perm()), Size: int64(zf.UncompressedSize64)}
	switch {
	case m.IsDir():
		hdr.Typeflag = tar.TypeDir
	case m&fs.ModeSymlink != 0:
		hdr.Typeflag = tar.TypeSymlink
	case m.IsRegular():
		hdr.Typeflag = tar.TypeReg
	default:
		hdr.Typeflag = tar.TypeChar
	}
	if hdr.Typeflag == tar.TypeDir || hdr.Typeflag == tar.TypeChar {
		return x.entry(hdr, nil)
	}
	rc, err := zf.Open()
	if err != nil {
		return fmt.Errorf("archive: %s: %w", zf.Name, err)
	}
	defer rc.Close()
	if hdr.Typeflag == tar.TypeSymlink {
		if zf.UncompressedSize64 > 4096 {
			return fmt.Errorf("archive: symlink %s has a target longer than 4096 bytes", zf.Name)
		}
		b, err := io.ReadAll(rc)
		if err != nil {
			return fmt.Errorf("archive: %s: %w", zf.Name, err)
		}
		hdr.Linkname = string(b)
		return x.entry(hdr, nil)
	}
	if err := x.entry(hdr, rc); err != nil {
		return err
	}
	// The CRC is verified only when the entry is read to EOF.
	var one [1]byte
	if _, err := io.ReadFull(rc, one[:]); !errors.Is(err, io.EOF) {
		if err == nil {
			err = zip.ErrFormat
		}
		return fmt.Errorf("archive: %s: %w", zf.Name, err)
	}
	return nil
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
	x.seen = true
	if !x.opts.StripTop {
		return strings.Join(parts, "/"), nil
	}
	if x.top == "" {
		x.top = parts[0]
	} else if parts[0] != x.top {
		return "", fmt.Errorf("archive: more than one top-level directory (%q, %q)", x.top, parts[0])
	}
	return strings.Join(parts[1:], "/"), nil
}

func (x *extractor) entry(hdr *tar.Header, r io.Reader) error {
	if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
		return nil
	}
	if err := x.count(); err != nil {
		return err
	}
	name, err := x.name(hdr.Name)
	if err != nil {
		return err
	}
	if name == "" {
		switch {
		case hdr.Typeflag == tar.TypeDir:
			return nil
		case x.opts.StripTop:
			return fmt.Errorf("archive: %q is not inside a top-level directory", hdr.Name)
		}
		return fmt.Errorf("archive: invalid entry name %q", hdr.Name)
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
		return x.write(name, target, r, hdr.Size, hdr.Mode)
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
			return fmt.Errorf("archive: symlink %s points outside the destination (%q)", name, t)
		}
		x.links = append(x.links, name)
		return os.Symlink(t, target)
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		return fmt.Errorf("archive: device or special file %s", name)
	}
	return fmt.Errorf("archive: unsupported entry type %q for %s", hdr.Typeflag, name)
}

func (x *extractor) write(name, target string, src io.Reader, size, mode int64) error {
	if size < 0 {
		return fmt.Errorf("archive: %s has an invalid size", name)
	}
	x.bytes += size
	if x.opts.MaxBytes > 0 && x.bytes > x.opts.MaxBytes {
		return x.tooLarge()
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(mode).Perm()|0o600)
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
		return wrap(err)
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
			return fmt.Errorf("archive: symlink %s points outside the destination", l)
		}
	}
	return nil
}
