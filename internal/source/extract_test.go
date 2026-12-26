package source

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var testLimits = limits{maxBytes: 1 << 20, maxFiles: 100}

func dir(name string) tarEntry {
	return tarEntry{hdr: tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755}}
}

func file(name, body string) tarEntry {
	return tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: name}, body: body}
}

func symlink(name, target string) tarEntry {
	return tarEntry{hdr: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}}
}

func hardlink(name, target string) tarEntry {
	return tarEntry{hdr: tar.Header{Typeflag: tar.TypeLink, Name: name, Linkname: target}}
}

func TestExtractValid(t *testing.T) {
	dst := t.TempDir()
	data := rawTarGz(t, []tarEntry{
		{hdr: tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "abc"}}},
		dir("o-r-abc/"),
		file("o-r-abc/a.txt", "a"),
		{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "o-r-abc/bin/x", Mode: 0o4775}, body: "#!/bin/sh\n"},
		symlink("o-r-abc/link", "a.txt"),
		symlink("o-r-abc/bin/up", "../a.txt"),
		symlink("o-r-abc/dangling", "missing/file"),
		hardlink("o-r-abc/hard", "o-r-abc/a.txt"),
	})
	if err := extractTarGz(bytes.NewReader(data), dst, testLimits); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "link")); err != nil || string(b) != "a" {
		t.Fatalf("symlink: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "hard")); err != nil || string(b) != "a" {
		t.Fatalf("hardlink copy: %q %v", b, err)
	}
	st, err := os.Stat(filepath.Join(dst, "bin", "x"))
	if err != nil || st.Mode()&os.ModeSetuid != 0 || st.Mode().Perm()&0o100 == 0 || st.Mode().Perm()&0o002 != 0 {
		t.Fatalf("only the exec bit is kept: %v %v", st.Mode(), err)
	}
}

func TestExtractRejectsMaliciousArchives(t *testing.T) {
	big := strings.Repeat("a", 100000)
	cases := []struct {
		name    string
		entries []tarEntry
		lim     limits
		want    string
		prepare func(t *testing.T, dst string)
	}{
		{name: "dotdot", entries: []tarEntry{dir("t/"), file("t/../evil", "x")}, want: "contains .."},
		{name: "dotdot only", entries: []tarEntry{file("../evil", "x")}, want: "contains .."},
		{name: "absolute", entries: []tarEntry{file("/abs/evil", "x")}, want: "absolute path"},
		{name: "escaping symlink", entries: []tarEntry{dir("t/"), symlink("t/evil", "../../outside")}, want: "points outside"},
		{name: "absolute symlink", entries: []tarEntry{dir("t/"), symlink("t/passwd", "/etc/passwd")}, want: "absolute target"},
		{name: "symlink chain", entries: []tarEntry{
			dir("t/"), dir("t/a/"), dir("t/a/b/"),
			symlink("t/a/b/l", "../.."),
			symlink("t/s", "a/b/l/../../../outside.txt"),
		}, want: "points outside", prepare: func(t *testing.T, dst string) {
			if err := os.WriteFile(filepath.Join(dst, "..", "..", "..", "outside.txt"), []byte("secret"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "write through symlink", entries: []tarEntry{dir("t/"), dir("t/sub/"), symlink("t/d", "sub"), file("t/d/f", "x")}, want: "inside the symlink"},
		{name: "overwrite symlink", entries: []tarEntry{dir("t/"), symlink("t/f", "g"), file("t/f", "x")}, want: "duplicate entry"},
		{name: "hardlink outside", entries: []tarEntry{dir("t/"), hardlink("t/h", "../../etc/passwd")}, want: "contains .."},
		{name: "hardlink absolute", entries: []tarEntry{dir("t/"), hardlink("t/h", "/etc/passwd")}, want: "absolute path"},
		{name: "hardlink to unknown", entries: []tarEntry{dir("t/"), hardlink("t/h", "t/missing")}, want: "not a regular file"},
		{name: "char device", entries: []tarEntry{dir("t/"), {hdr: tar.Header{Typeflag: tar.TypeChar, Name: "t/tty", Devmajor: 5}}}, want: "device or special file"},
		{name: "block device", entries: []tarEntry{dir("t/"), {hdr: tar.Header{Typeflag: tar.TypeBlock, Name: "t/sda", Devmajor: 8}}}, want: "device or special file"},
		{name: "fifo", entries: []tarEntry{dir("t/"), {hdr: tar.Header{Typeflag: tar.TypeFifo, Name: "t/p"}}}, want: "device or special file"},
		{name: "two top-level dirs", entries: []tarEntry{file("a/x", "x"), file("b/y", "y")}, want: "more than one top-level directory"},
		{name: "top-level file", entries: []tarEntry{file("README", "x")}, want: "not inside a top-level directory"},
		{name: "too many files", entries: []tarEntry{dir("t/"), file("t/1", ""), file("t/2", ""), file("t/3", ""), file("t/4", "")}, lim: limits{maxBytes: 1 << 20, maxFiles: 3}, want: "more than 3 entries"},
		{name: "too large uncompressed", entries: []tarEntry{dir("t/"), file("t/big", big)}, lim: limits{maxBytes: 4096, maxFiles: 10}, want: "size limit"},
		{name: "too large compressed", entries: []tarEntry{dir("t/"), file("t/big", big)}, lim: limits{maxBytes: 16, maxFiles: 10}, want: "size limit"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "cache", "key", "snap")
			if err := os.MkdirAll(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			if c.prepare != nil {
				c.prepare(t, dst)
			}
			lim := c.lim
			if lim.maxFiles == 0 {
				lim = testLimits
			}
			err := extractTarGz(bytes.NewReader(rawTarGz(t, c.entries)), dst, lim)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
			if _, err := os.Lstat(filepath.Join(dst, "..", "evil")); err == nil {
				t.Fatal("wrote outside the destination")
			}
		})
	}
}

func TestExtractSizeErrorIsTyped(t *testing.T) {
	data := rawTarGz(t, []tarEntry{dir("t/"), file("t/big", strings.Repeat("a", 100000))})
	err := extractTarGz(bytes.NewReader(data), t.TempDir(), limits{maxBytes: 4096, maxFiles: 10})
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestCheckTree(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(root, "ok")); err != nil {
		t.Fatal(err)
	}
	if err := checkTree(root, testLimits); err != nil {
		t.Fatal(err)
	}
	if err := checkTree(root, limits{maxBytes: 2, maxFiles: 10}); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("size: %v", err)
	}
	if err := os.Symlink("../../etc", filepath.Join(root, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := checkTree(root, testLimits); err == nil || !strings.Contains(err.Error(), "points outside") {
		t.Fatalf("escape: %v", err)
	}
}
