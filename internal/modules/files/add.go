package files

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/spec"
	"msw/internal/ytree"
)

// AddRequest describes one live path to bring under msw.
type AddRequest struct {
	Path    string
	As      string
	Method  string
	Encrypt bool
	Ignore  []string
	Force   bool
}

// Added is the outcome of Adder.Add: the source written and the spec entry that manages it.
type Added struct {
	Dest  string
	Scope string
	// Source is the absolute path of the new source; Rel is it relative to the root spec directory.
	Source string
	Rel    string
	// Key is the files key, relative to the file that will hold the entry.
	Key      string
	Entry    *ytree.Node
	Method   string
	Dir      bool
	Warnings []string
}

// Adder copies live files into the repo as sources.
type Adder struct {
	RT *modules.Runtime
	// RootDir holds the root spec; sources go under RootDir/files by default.
	RootDir string
	// TargetDir holds the spec or layer that gets the entry.
	TargetDir string
	// Encrypt returns the SOPS ciphertext of plain as if it were the file at name.
	Encrypt func(ctx context.Context, name string, plain []byte) ([]byte, error)

	fs fsx.Inspector
}

var sensitiveHints = []string{".ssh/", ".gnupg/", ".netrc", ".aws/credentials", ".kube/config", ".docker/config.json", ".pgpass", ".git-credentials", "token", "secret", "password", "id_rsa", "id_ed25519", "id_ecdsa"}

// LooksSensitive reports paths that usually hold credentials.
func LooksSensitive(p string) bool {
	l := strings.ToLower(p)
	return slices.ContainsFunc(sensitiveHints, func(h string) bool { return strings.Contains(l, h) })
}

// DefaultSource is the source path, relative to the root spec directory, for a dest.
func DefaultSource(dest string) string {
	if rel, ok := strings.CutPrefix(dest, "~/"); ok {
		rel = strings.TrimPrefix(rel, ".config/")
		rel = strings.TrimPrefix(rel, ".")
		return "files/" + rel
	}
	return "files" + dest
}

func managedDests(rt *modules.Runtime) map[string]string {
	out := map[string]string{}
	if rt.Spec == nil {
		return out
	}
	for scope, m := range map[string]map[string]spec.FileEntry{ScopeUser: rt.Spec.Files.User, ScopeSystem: rt.Spec.Files.System} {
		for key, e := range m {
			out[strings.TrimSuffix(fsx.CleanDest(e.Dest), "/")] = "files." + scope + "." + key
		}
	}
	for dest := range rt.Spec.Edits {
		out[fsx.CleanDest(dest)] = "edits." + dest
	}
	return out
}

func (a *Adder) Add(ctx context.Context, req AddRequest) (*Added, error) {
	rt := a.RT
	method := req.Method
	if method == "" {
		method = MethodCopy
	}
	if method != MethodCopy && method != MethodSymlink && method != MethodTemplate {
		return nil, fmt.Errorf("method must be copy, symlink or template")
	}
	if req.Encrypt && method != MethodCopy {
		return nil, fmt.Errorf("--encrypt works with method copy only")
	}
	abs := req.Path
	if rest, ok := strings.CutPrefix(abs, "~/"); ok {
		abs = filepath.Join(rt.Facts.Home, rest)
	}
	abs, err := filepath.Abs(abs)
	if err != nil {
		return nil, err
	}
	res := &Added{Method: method, Scope: ScopeSystem, Dest: abs}
	if home := filepath.Clean(rt.Facts.Home); home != "" && strings.HasPrefix(abs, home+"/") {
		res.Scope, res.Dest = ScopeUser, "~/"+filepath.ToSlash(strings.TrimPrefix(abs, home+"/"))
	}
	system := res.Scope == ScopeSystem
	lf, err := a.fs.Inspect(ctx, rt, abs, system, true)
	if err != nil {
		return nil, err
	}
	switch {
	case !lf.Exists:
		return nil, fmt.Errorf("%s does not exist", req.Path)
	case lf.Link:
		return nil, fmt.Errorf("%s is a symlink (to %s); add the file it points to", req.Path, lf.Target)
	}
	res.Dir = lf.Dir
	if by, ok := managedDests(rt)[res.Dest]; ok {
		return nil, fmt.Errorf("%s is already managed by %s", res.Dest, by)
	}
	if res.Dir && (req.Encrypt || method == MethodTemplate) {
		return nil, fmt.Errorf("%s is a directory; --encrypt and method template work on single files", res.Dest)
	}
	rel := req.As
	if rel == "" {
		rel = DefaultSource(res.Dest)
		if method == MethodTemplate && !strings.HasSuffix(rel, ".tmpl") {
			rel += ".tmpl"
		}
		if req.Encrypt {
			rel += ".sops"
		}
	}
	src := rel
	if !filepath.IsAbs(src) {
		src = filepath.Join(a.RootDir, filepath.FromSlash(rel))
	}
	src = filepath.Clean(src)
	if r, err := filepath.Rel(a.RootDir, src); err != nil || r == ".." || strings.HasPrefix(r, "../") {
		return nil, fmt.Errorf("--as %s is outside the spec directory %s", req.As, a.RootDir)
	} else {
		res.Rel = filepath.ToSlash(r)
	}
	res.Source = src
	if _, err := os.Lstat(src); err == nil && !req.Force {
		return nil, fmt.Errorf("%s already exists; pass --force to overwrite it", res.Rel)
	}
	if !req.Encrypt && LooksSensitive(res.Dest) {
		res.Warnings = append(res.Warnings, res.Dest+" looks like it holds credentials; consider --encrypt")
	}
	key, err := filepath.Rel(a.TargetDir, src)
	if err != nil {
		return nil, err
	}
	res.Key = filepath.ToSlash(key)
	if res.Dir {
		res.Key += "/"
		if err := a.copyTree(abs, src, req.Ignore); err != nil {
			return nil, err
		}
		res.Entry = entryNode(res.Dest+"/", method, "", lf, system, rt, req.Ignore)
		return res, nil
	}
	data := lf.Content
	readable := lf.Mode&0o004 != 0
	mode := uint32(0o644)
	if lf.Mode&0o100 != 0 {
		mode = 0o755
	}
	switch {
	case req.Encrypt:
		if a.Encrypt == nil {
			return nil, errors.New("encryption is not available")
		}
		if data, err = a.Encrypt(ctx, src, data); err != nil {
			return nil, err
		}
	case !readable:
		mode &^= 0o077
		res.Warnings = append(res.Warnings, res.Rel+" is written 0600 because "+res.Dest+" is not world-readable; consider --encrypt")
	}
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		return nil, err
	}
	if err := fsx.WriteAtomic(src, data, mode); err != nil {
		return nil, err
	}
	res.Entry = entryNode(res.Dest, method, liveModeOverride(lf.Mode, req.Encrypt), lf, system, rt, nil)
	return res, nil
}

// liveModeOverride is the mode to record when the files default (0644, 0755 for executables, 0600 for SOPS) would change it.
func liveModeOverride(m uint32, encrypted bool) string {
	def := uint32(0o644)
	switch {
	case encrypted && m&0o100 != 0:
		def = 0o700
	case encrypted:
		def = 0o600
	case m&0o100 != 0:
		def = 0o755
	}
	if m&0o7777 == def {
		return ""
	}
	return fsx.FmtMode(m & 0o7777)
}

func entryNode(dest, method, mode string, lf *fsx.File, system bool, rt *modules.Runtime, ignore []string) *ytree.Node {
	n := ytree.NewMap()
	n.Set("dest", ytree.NewString(dest))
	if method != MethodCopy {
		n.Set("method", ytree.NewString(method))
	}
	if mode != "" && method != MethodSymlink {
		n.Set("mode", ytree.NewString(mode))
	}
	if system && method != MethodSymlink {
		if lf.Owner != "" && lf.Owner != "root" {
			n.Set("owner", ytree.NewString(lf.Owner))
		}
		if lf.Group != "" && lf.Group != fsx.DefaultGroup(rt) {
			n.Set("group", ytree.NewString(lf.Group))
		}
	}
	if len(ignore) > 0 {
		n.Set("ignore", ytree.NewStrings(ignore...))
	}
	if len(n.Entries) == 1 {
		return ytree.NewString(dest)
	}
	return n
}

func addIgnored(rel string, globs []string) bool {
	for _, g := range globs {
		if ok, _ := path.Match(g, rel); ok {
			return true
		}
		if ok, _ := path.Match(g, path.Base(rel)); ok {
			return true
		}
	}
	return false
}

func (a *Adder) copyTree(from, to string, ignore []string) error {
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("%w; msw files add copies directories without sudo", err)
			}
			return err
		}
		rel, _ := filepath.Rel(from, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return os.MkdirAll(to, 0o755)
		}
		if d.Name() == ".git" || addIgnored(rel, ignore) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dst := filepath.Join(to, filepath.FromSlash(rel))
		switch {
		case d.IsDir():
			return os.MkdirAll(dst, 0o755)
		case d.Type()&fs.ModeSymlink != 0:
			t, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(t, dst)
		case !d.Type().IsRegular():
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return fsx.WriteAtomic(dst, data, fsx.UnixMode(fi.Mode())&0o777)
	})
}
