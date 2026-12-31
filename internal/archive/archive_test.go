package archive

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type ent struct {
	name, body, link string
	typ              byte
	mode             int64
}

func dir(name string) ent {
	return ent{name: name, typ: tar.TypeDir, mode: 0o755}
}

func file(name, body string) ent {
	return ent{name: name, body: body, typ: tar.TypeReg, mode: 0o644}
}

func symlink(name, target string) ent {
	return ent{name: name, link: target, typ: tar.TypeSymlink, mode: 0o777}
}

func hardlink(name, target string) ent {
	return ent{name: name, link: target, typ: tar.TypeLink, mode: 0o644}
}

func special(name string, typ byte) ent {
	return ent{name: name, typ: typ, mode: 0o644}
}

func tarData(t *testing.T, ents ...ent) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range ents {
		h := &tar.Header{Typeflag: e.typ, Name: e.name, Linkname: e.link, Mode: e.mode}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipData(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func bzip2Data(t *testing.T, b []byte) []byte {
	t.Helper()
	bin, err := exec.LookPath("bzip2")
	if err != nil {
		t.Skip("bzip2 not installed")
	}
	cmd := exec.Command(bin, "-c")
	cmd.Stdin = bytes.NewReader(b)
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("bzip2: %v", err)
	}
	return out
}

func tgz(t *testing.T, ents ...ent) []byte {
	t.Helper()
	return gzipData(t, tarData(t, ents...))
}

func zipData(t *testing.T, ents ...ent) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range ents {
		fh := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		body := e.body
		switch e.typ {
		case tar.TypeDir:
			fh.SetMode(fs.ModeDir | 0o755)
		case tar.TypeSymlink:
			fh.SetMode(fs.ModeSymlink | 0o777)
			body = e.link
		case tar.TypeFifo:
			fh.SetMode(fs.ModeNamedPipe | 0o644)
		default:
			m := fs.FileMode(e.mode).Perm()
			if e.mode&0o4000 != 0 {
				m |= fs.ModeSetuid
			}
			fh.SetMode(m)
		}
		w, err := zw.CreateHeader(fh)
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			if _, err := w.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func extract(t *testing.T, data []byte, name string, opts Options) (string, error) {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "out")
	return dst, Extract(bytes.NewReader(data), name, dst, opts)
}

func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			l, err := os.Readlink(p)
			got[rel] = "-> " + l
			return err
		case d.IsDir():
			got[rel] = "/"
		default:
			b, err := os.ReadFile(p)
			got[rel] = string(b)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func wantTree(t *testing.T, root string, want map[string]string) {
	t.Helper()
	if got := tree(t, root); !maps.Equal(got, want) {
		t.Fatalf("tree:\n got %v\nwant %v", got, want)
	}
}

func prefixed(prefix string, m map[string]string) map[string]string {
	out := map[string]string{strings.TrimSuffix(prefix, "/"): "/"}
	for k, v := range m {
		out[prefix+k] = v
	}
	return out
}

func onlyChild(t *testing.T, dst string) {
	t.Helper()
	ents, err := os.ReadDir(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 || ents[0].Name() != filepath.Base(dst) {
		t.Fatalf("wrote next to the destination: %v", ents)
	}
}

var sample = []ent{dir("top/"), file("top/a", "A"), dir("top/sub/"), file("top/sub/b", "B"), symlink("top/l", "a")}

var sampleTree = map[string]string{"a": "A", "sub": "/", "sub/b": "B", "l": "-> a"}

func TestFormat(t *testing.T) {
	for name, want := range map[string]string{
		"x.tar.gz": "tar.gz", "X.TGZ": "tar.gz", "x.tar.bz2": "tar.bz2", "x.tbz2": "tar.bz2", "x.tbz": "tar.bz2",
		"x.tar.xz": "tar.xz", "x.txz": "tar.xz", "x.tar.zst": "tar.zst", "x.tzst": "tar.zst", "x.tar": "tar",
		"x.zip": "zip", "x.gz": "gz", "x": "raw", "x.bz2": "raw", "x.tar.gz.sig": "raw",
	} {
		if got := Format(name); got != want {
			t.Errorf("Format(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		data func(t *testing.T) []byte
	}{
		{"a.tar", func(t *testing.T) []byte { return tarData(t, sample...) }},
		{"a.tar.gz", func(t *testing.T) []byte { return gzipData(t, tarData(t, sample...)) }},
		{"a.tgz", func(t *testing.T) []byte { return gzipData(t, tarData(t, sample...)) }},
		{"a.tar.bz2", func(t *testing.T) []byte { return bzip2Data(t, tarData(t, sample...)) }},
		{"a.zip", func(t *testing.T) []byte { return zipData(t, sample...) }},
		{"a.gz", func(t *testing.T) []byte { return gzipData(t, tarData(t, sample...)) }},
		{"asset.bin", func(t *testing.T) []byte { return gzipData(t, tarData(t, sample...)) }},
		{"asset", func(t *testing.T) []byte { return zipData(t, sample...) }},
		{"asset.dat", func(t *testing.T) []byte { return tarData(t, sample...) }},
		{"asset.bz", func(t *testing.T) []byte { return bzip2Data(t, tarData(t, sample...)) }},
	}
	for _, c := range cases {
		for _, strip := range []bool{true, false} {
			t.Run(c.name+map[bool]string{true: "/strip", false: "/keep"}[strip], func(t *testing.T) {
				opts := Options{StripTop: strip, MaxBytes: 1 << 20, MaxFiles: 100}
				dst, err := extract(t, c.data(t), c.name, opts)
				if err != nil {
					t.Fatal(err)
				}
				if strip {
					wantTree(t, dst, sampleTree)
				} else {
					wantTree(t, dst, prefixed("top/", sampleTree))
				}
			})
		}
	}
}

func TestKeepsLooseEntriesWithoutStripTop(t *testing.T) {
	dst, err := extract(t, tarData(t, file("README", "r"), file("bin/tool", "t"), file("./x", "x")), "a.tar", Options{})
	if err != nil {
		t.Fatal(err)
	}
	wantTree(t, dst, map[string]string{"README": "r", "bin": "/", "bin/tool": "t", "x": "x"})
}

func TestModes(t *testing.T) {
	ents := []ent{
		{name: "suid", typ: tar.TypeReg, mode: 0o4755, body: "#!/bin/sh\n"},
		{name: "private", typ: tar.TypeReg, mode: 0o600, body: "p"},
		{name: "none", typ: tar.TypeReg, mode: 0, body: "n"},
	}
	for _, format := range []string{"a.tar", "a.zip"} {
		t.Run(format, func(t *testing.T) {
			data := tarData(t, ents...)
			if format == "a.zip" {
				data = zipData(t, ents...)
			}
			dst, err := extract(t, data, format, Options{})
			if err != nil {
				t.Fatal(err)
			}
			mode := func(n string) fs.FileMode {
				st, err := os.Stat(filepath.Join(dst, n))
				if err != nil {
					t.Fatal(err)
				}
				return st.Mode()
			}
			if m := mode("suid"); m&(fs.ModeSetuid|fs.ModeSetgid) != 0 || m.Perm()&0o100 == 0 {
				t.Errorf("suid: %v", m)
			}
			if m := mode("private"); m.Perm() != 0o600 {
				t.Errorf("private: %v", m)
			}
			if m := mode("none"); m.Perm()&0o600 != 0o600 {
				t.Errorf("none: %v", m)
			}
		})
	}
}

func TestSingleFiles(t *testing.T) {
	dst, err := extract(t, []byte("\x7fELF..."), "tool-linux-amd64", Options{MaxBytes: 7})
	if err != nil {
		t.Fatal(err)
	}
	wantTree(t, dst, map[string]string{"tool-linux-amd64": "\x7fELF..."})
	if st, err := os.Stat(filepath.Join(dst, "tool-linux-amd64")); err != nil || st.Mode().Perm()&0o111 != 0 {
		t.Fatalf("raw file mode: %v %v", st.Mode(), err)
	}

	dst, err = extract(t, gzipData(t, []byte("payload")), "tool.GZ", Options{})
	if err != nil {
		t.Fatal(err)
	}
	wantTree(t, dst, map[string]string{"tool": "payload"})

	dst, err = extract(t, gzipData(t, []byte("payload")), "tool", Options{})
	if err != nil {
		t.Fatal(err)
	}
	wantTree(t, dst, map[string]string{"tool": "payload"})

	if _, err := extract(t, []byte("12345678"), "tool", Options{MaxBytes: 7}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("raw over the limit: %v", err)
	}
	if _, err := extract(t, gzipData(t, bytes.Repeat([]byte("a"), 100000)), "tool.gz", Options{MaxBytes: 4096}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("gz over the limit: %v", err)
	}
	if _, err := extract(t, []byte("x"), "../tool", Options{}); err == nil || !strings.Contains(err.Error(), "invalid file name") {
		t.Fatalf("bad name: %v", err)
	}
}

func TestSniff(t *testing.T) {
	for want, magic := range map[string][]byte{
		"gz":      {0x1f, 0x8b, 8},
		"bz2":     []byte("BZh91AY"),
		"tar.xz":  {0xfd, '7', 'z', 'X', 'Z', 0, 0},
		"tar.zst": {0x28, 0xb5, 0x2f, 0xfd, 0},
		"zip":     []byte("PK\x03\x04...."),
		"tar":     tarData(t, file("a", "a")),
		"raw":     []byte("#!/bin/sh\n"),
	} {
		if got := sniff(bufio.NewReader(bytes.NewReader(magic))); got != want {
			t.Errorf("sniff %q: got %q", want, got)
		}
	}
}

func TestDestination(t *testing.T) {
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Extract(bytes.NewReader(tarData(t, sample...)), "a.tar", dst, Options{}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("non-empty destination: %v", err)
	}
	empty := t.TempDir()
	if err := Extract(bytes.NewReader(tarData(t, sample...)), "a.tar", empty, Options{StripTop: true}); err != nil {
		t.Fatal(err)
	}
	wantTree(t, empty, sampleTree)
}

func TestRejects(t *testing.T) {
	big := strings.Repeat("a", 100000)
	type tc struct {
		name string
		data []byte
		opts Options
		want string
	}
	tarCases := func(t *testing.T) []tc {
		return []tc{
			{name: "dotdot", data: tgz(t, file("../x", "x")), want: "contains .."},
			{name: "dotdot inside", data: tgz(t, dir("t/"), file("t/../../x", "x")), want: "contains .."},
			{name: "absolute", data: tgz(t, file("/etc/x", "x")), want: "absolute path"},
			{name: "escaping symlink", data: tgz(t, symlink("l", "../outside")), want: "points outside"},
			{name: "absolute symlink", data: tgz(t, symlink("l", "/etc/passwd")), want: "absolute target"},
			{name: "symlink chain", data: tgz(t, dir("a/"), dir("a/b/"), symlink("a/b/l", "../.."), symlink("s", "a/b/l/..")), want: "points outside"},
			{name: "write through symlink", data: tgz(t, dir("d/"), symlink("l", "d"), file("l/f", "x")), want: "inside the symlink"},
			{name: "overwrite symlink", data: tgz(t, symlink("f", "g"), file("f", "x")), want: "duplicate entry"},
			{name: "hardlink escape", data: tgz(t, hardlink("h", "../../etc/passwd")), want: "contains .."},
			{name: "hardlink absolute", data: tgz(t, hardlink("h", "/etc/passwd")), want: "absolute path"},
			{name: "hardlink unknown", data: tgz(t, hardlink("h", "missing")), want: "not a regular file"},
			{name: "char device", data: tgz(t, special("tty", tar.TypeChar)), want: "device or special file"},
			{name: "fifo", data: tgz(t, special("p", tar.TypeFifo)), want: "device or special file"},
			{name: "two top-level dirs", data: tgz(t, file("a/x", "x"), file("b/y", "y")), opts: Options{StripTop: true}, want: "more than one top-level directory"},
			{name: "top-level file", data: tgz(t, file("README", "x")), opts: Options{StripTop: true}, want: "not inside a top-level directory"},
			{name: "too many files", data: tgz(t, file("1", ""), file("2", ""), file("3", "")), opts: Options{MaxFiles: 2}, want: "more than 2 entries"},
			{name: "too large", data: tgz(t, file("big", big)), opts: Options{MaxBytes: 4096}, want: "size limit"},
			{name: "too large compressed", data: tgz(t, file("big", big)), opts: Options{MaxBytes: 16}, want: "size limit"},
			{name: "empty", data: tgz(t), want: "archive: empty"},
		}
	}
	zipCases := func(t *testing.T) []tc {
		return []tc{
			{name: "dotdot", data: zipData(t, file("../x", "x")), want: "contains .."},
			{name: "absolute", data: zipData(t, file("/etc/x", "x")), want: "absolute path"},
			{name: "escaping symlink", data: zipData(t, dir("t/"), symlink("t/l", "../../outside")), want: "points outside"},
			{name: "absolute symlink", data: zipData(t, symlink("l", "/etc/passwd")), want: "absolute target"},
			{name: "write through symlink", data: zipData(t, dir("d/"), symlink("l", "d"), file("l/f", "x")), want: "inside the symlink"},
			{name: "fifo", data: zipData(t, special("p", tar.TypeFifo)), want: "device or special file"},
			{name: "two top-level dirs", data: zipData(t, file("a/x", "x"), file("b/y", "y")), opts: Options{StripTop: true}, want: "more than one top-level directory"},
			{name: "too many files", data: zipData(t, file("1", ""), file("2", ""), file("3", "")), opts: Options{MaxFiles: 2}, want: "more than 2 entries"},
			{name: "too large", data: zipData(t, file("big", big)), opts: Options{MaxBytes: 4096}, want: "size limit"},
		}
	}
	for format, cases := range map[string]func(*testing.T) []tc{"a.tar.gz": tarCases, "a.zip": zipCases} {
		for _, c := range cases(t) {
			t.Run(format+"/"+c.name, func(t *testing.T) {
				dst, err := extract(t, c.data, format, c.opts)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("want %q, got %v", c.want, err)
				}
				if strings.Contains(c.want, "size limit") && !errors.Is(err, ErrTooLarge) {
					t.Fatalf("not ErrTooLarge: %v", err)
				}
				onlyChild(t, dst)
			})
		}
	}
}

func TestCheckTreeHardLinkOutside(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "a"), filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	x := &extractor{}
	if err := x.checkTree(root); err != nil {
		t.Fatalf("links inside the tree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "secret"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(base, "secret"), filepath.Join(root, "h")); err != nil {
		t.Fatal(err)
	}
	if err := x.checkTree(root); err == nil || !strings.Contains(err.Error(), "hard link h points outside") {
		t.Fatalf("got %v", err)
	}
}

func cliArchive(t *testing.T, args ...string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "a")
	cmd := exec.Command("tar", append([]string{"-c", "-f", out}, args...)...)
	cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("tar %v: %v: %s", args, err, b)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func write(t *testing.T, p, body string, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestTarCLI(t *testing.T) {
	bins := []string{"tar"}
	if p, err := exec.LookPath("gtar"); err == nil {
		bins = append(bins, p)
	}
	comps := map[string]string{"a.tar.xz": "-J", "a.tar.zst": "--zstd"}
	for _, bin := range bins {
		for _, name := range slices.Sorted(maps.Keys(comps)) {
			flag := comps[name]
			t.Run(filepath.Base(bin)+"/"+name, func(t *testing.T) {
				opts := Options{Tar: bin, MaxBytes: 1 << 20, MaxFiles: 100}

				t.Run("round trip", func(t *testing.T) {
					src := t.TempDir()
					write(t, filepath.Join(src, "top", "a"), "A", 0o644)
					write(t, filepath.Join(src, "top", "x"), "#!/bin/sh\n", 0o755)
					write(t, filepath.Join(src, "top", "ro", "b"), "B", 0o644)
					if err := os.Symlink("a", filepath.Join(src, "top", "l")); err != nil {
						t.Fatal(err)
					}
					if err := os.Link(filepath.Join(src, "top", "a"), filepath.Join(src, "top", "h")); err != nil {
						t.Fatal(err)
					}
					ro := filepath.Join(src, "top", "ro")
					if err := os.Chmod(ro, 0o555); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
					data := cliArchive(t, flag, "-C", src, "top")
					want := map[string]string{"a": "A", "x": "#!/bin/sh\n", "ro": "/", "ro/b": "B", "l": "-> a", "h": "A"}

					strip := opts
					strip.StripTop = true
					dst, err := extract(t, data, name, strip)
					if err != nil {
						t.Fatal(err)
					}
					wantTree(t, dst, want)
					onlyChild(t, dst)
					if st, err := os.Stat(filepath.Join(dst, "ro")); err != nil || st.Mode().Perm()&0o700 != 0o700 {
						t.Fatalf("read-only dir: %v %v", st.Mode(), err)
					}
					if st, err := os.Stat(filepath.Join(dst, "x")); err != nil || st.Mode().Perm()&0o100 == 0 {
						t.Fatalf("exec bit: %v %v", st.Mode(), err)
					}

					dst, err = extract(t, data, name, opts)
					if err != nil {
						t.Fatal(err)
					}
					wantTree(t, dst, prefixed("top/", want))

					dst, err = extract(t, data, "asset", opts)
					if err != nil {
						t.Fatal(err)
					}
					wantTree(t, dst, prefixed("top/", want))
				})

				reject := func(t *testing.T, data []byte, o Options, want string) {
					t.Helper()
					dst, err := extract(t, data, name, o)
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("want %q, got %v", want, err)
					}
					onlyChild(t, dst)
				}

				t.Run("escaping symlink", func(t *testing.T) {
					src := t.TempDir()
					write(t, filepath.Join(src, "top", "a"), "A", 0o644)
					if err := os.Symlink("../../outside", filepath.Join(src, "top", "evil")); err != nil {
						t.Fatal(err)
					}
					reject(t, cliArchive(t, flag, "-C", src, "top"), opts, "points outside")
				})

				t.Run("absolute name", func(t *testing.T) {
					src := t.TempDir()
					write(t, filepath.Join(src, "abs"), "x", 0o644)
					reject(t, cliArchive(t, flag, "-P", filepath.Join(src, "abs")), opts, "absolute path")
				})

				t.Run("limits", func(t *testing.T) {
					src := t.TempDir()
					for _, n := range []string{"1", "2", "3"} {
						write(t, filepath.Join(src, "top", n), n, 0o644)
					}
					write(t, filepath.Join(src, "top", "zeros"), strings.Repeat("\x00", 1<<20), 0o644)
					data := cliArchive(t, flag, "-C", src, "top")
					reject(t, data, Options{Tar: bin, MaxFiles: 3}, "more than 3 entries")
					reject(t, data, Options{Tar: bin, MaxBytes: 64 << 10}, "size limit")
				})

				t.Run("top level", func(t *testing.T) {
					src := t.TempDir()
					write(t, filepath.Join(src, "a", "x"), "x", 0o644)
					write(t, filepath.Join(src, "b", "y"), "y", 0o644)
					write(t, filepath.Join(src, "README"), "r", 0o644)
					strip := Options{Tar: bin, StripTop: true}
					reject(t, cliArchive(t, flag, "-C", src, "a", "b"), strip, "more than one top-level directory")
					reject(t, cliArchive(t, flag, "-C", src, "README"), strip, "not inside a top-level directory")
				})
			})
		}
	}
}

func TestTarCLIMissingBinary(t *testing.T) {
	_, err := extract(t, []byte{0xfd, '7', 'z', 'X', 'Z', 0}, "a.tar.xz", Options{Tar: filepath.Join(t.TempDir(), "no-tar")})
	if err == nil {
		t.Fatal("want an error")
	}
}
