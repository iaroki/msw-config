package source

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"msw/internal/archive"
)

type limits struct {
	maxBytes int64
	maxFiles int
}

var errTooLarge = archive.ErrTooLarge

func extractTarGz(src io.Reader, dst string, lim limits) error {
	return archive.Extract(src, "src.tar.gz", dst, archive.Options{StripTop: true, MaxBytes: lim.maxBytes, MaxFiles: lim.maxFiles})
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
