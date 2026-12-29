package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"

	"msw/internal/modules"
	"msw/internal/spec"
	"msw/internal/ytree"
)

// Data is one desired file.
type Data struct {
	Scope string
	// Key is the source as written in the spec, plus the relative path for directory sources.
	Key string
	// Dest is the destination as written, with ~ kept; it is the address id.
	Dest   string
	Path   string
	Method string
	// Source is the local source file; empty for inline content.
	Source string
	Remote bool
	Entry  spec.FileEntry

	srcMode fs.FileMode
	body    *body
}

type body struct {
	data []byte
	// sourceSHA is the sha256 of the ciphertext (SOPS) or the template source; never of plaintext secrets.
	sourceSHA string
	sensitive bool
	// mask is set for a template whose only sensitive content comes from secrets and sensitive vars.
	mask    *mask
	unknown error
	err     error
}

func (d *Data) mode() uint32 {
	if d.Entry.Mode != "" {
		if v, err := strconv.ParseUint(d.Entry.Mode, 8, 32); err == nil {
			return uint32(v)
		}
	}
	exec := d.srcMode&0o100 != 0
	sensitive := d.body != nil && d.body.sensitive
	switch {
	case sensitive && exec:
		return 0o700
	case sensitive:
		return 0o600
	case exec:
		return 0o755
	}
	return 0o644
}

func (d *Data) owner() string {
	if d.Entry.Owner != "" {
		return d.Entry.Owner
	}
	return "root"
}

func (d *Data) group(rt *modules.Runtime) string {
	if d.Entry.Group != "" {
		return d.Entry.Group
	}
	if rt.Facts.OS == "darwin" {
		return "wheel"
	}
	return "root"
}

func (d *Data) linkTarget() string {
	if abs, err := filepath.Abs(d.Source); err == nil {
		return abs
	}
	return d.Source
}

func fmtMode(m uint32) string { return fmt.Sprintf("%04o", m) }

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func cleanDest(dest string) string {
	if dest == "~" || strings.HasPrefix(dest, "~/") {
		return "~" + path.Clean("/"+strings.TrimPrefix(dest, "~"))
	}
	return path.Clean(dest)
}

func expandHome(rt *modules.Runtime, dest string) string {
	if dest == "~" || strings.HasPrefix(dest, "~/") {
		home := rt.Facts.Home
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		return filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(dest, "~")))
	}
	return filepath.FromSlash(dest)
}

func expand(rt *modules.Runtime, scope, key string, e spec.FileEntry) ([]*Data, error) {
	method := e.Method
	if method == "" {
		method = MethodCopy
	}
	base := &Data{Scope: scope, Key: key, Dest: cleanDest(e.Dest), Method: method, Entry: e, Remote: e.Src.Remote != nil}
	if e.Content != "" {
		return []*Data{base}, nil
	}
	if base.Remote && rt.Materialize != nil {
		if err := rt.Materialize(context.Background(), e.Src); err != nil {
			return nil, fmt.Errorf("files.%s.%s: %w", scope, key, err)
		}
	}
	src := e.Src.Path
	st, err := os.Stat(src)
	if err != nil {
		return nil, fmt.Errorf("files.%s.%s: %w", scope, key, err)
	}
	if !st.IsDir() {
		if strings.HasSuffix(key, "/") {
			return nil, fmt.Errorf("files.%s.%s: source is not a directory", scope, key)
		}
		base.Source, base.srcMode = src, st.Mode()
		if strings.HasSuffix(e.Dest, "/") {
			base.Dest = cleanDest(e.Dest + destName(rt, base, filepath.Base(src)))
		}
		return []*Data{base}, nil
	}
	prefix := strings.TrimSuffix(key, "/") + "/"
	destDir := strings.TrimSuffix(e.Dest, "/") + "/"
	var out []*Data
	err = filepath.WalkDir(src, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == src {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if de.Name() == ".git" || ignored(e.Ignore, rel, de.Name()) {
			if de.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if de.IsDir() {
			return nil
		}
		info, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("files.%s.%s: %w", scope, key, err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		d := *base
		d.Key, d.Source, d.srcMode = prefix+rel, p, info.Mode()
		d.Dest = cleanDest(destDir + destName(rt, &d, rel))
		out = append(out, &d)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func ignored(patterns []string, rel, name string) bool {
	for _, p := range patterns {
		p = strings.TrimSuffix(p, "/")
		if ok, _ := path.Match(p, rel); ok {
			return true
		}
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

// destName drops .tmpl from templates and .sops from SOPS files placed into a destination directory.
func destName(rt *modules.Runtime, d *Data, rel string) string {
	dir, name := path.Split(rel)
	if d.Method == MethodTemplate {
		name = strings.TrimSuffix(name, ".tmpl")
	}
	if d.Entry.Decrypt != "none" && strings.Contains(name, ".sops") {
		if data, err := os.ReadFile(d.Source); err == nil && isSops(rt, d, data) {
			if strings.HasSuffix(name, ".sops") {
				name = strings.TrimSuffix(name, ".sops")
			} else if i := strings.LastIndex(name, ".sops."); i >= 0 {
				name = name[:i] + name[i+len(".sops"):]
			}
		}
	}
	return dir + name
}

func isSops(rt *modules.Runtime, d *Data, data []byte) bool {
	switch d.Entry.Decrypt {
	case "sops":
		return true
	case "none":
		return false
	}
	return rt.Secrets != nil && rt.Secrets.IsSops(d.Source, data)
}

func (m *Mod) load(rt *modules.Runtime, d *Data) *body {
	if d.body != nil {
		return d.body
	}
	b := &body{}
	d.body = b
	e := d.Entry
	var raw []byte
	sops := false
	if e.Content != "" {
		if d.Method == MethodSymlink {
			b.err = fmt.Errorf("%s: inline content cannot be symlinked", d.Key)
			return b
		}
		raw = []byte(e.Content)
		b.sensitive = e.Sensitive
		if e.Sensitive && strings.Contains(e.Content, "ENC[") {
			b.unknown = fmt.Errorf("%w: content holds an encrypted value", spec.ErrNoKey)
			return b
		}
	} else {
		data, err := os.ReadFile(d.Source)
		if err != nil {
			b.err = err
			return b
		}
		raw = data
		sops = isSops(rt, d, data)
		b.sensitive = e.Sensitive || sops
		if sops {
			if d.Method == MethodSymlink {
				b.err = fmt.Errorf("%s is a SOPS file and cannot be symlinked; use method copy", d.Key)
				return b
			}
			b.sourceSHA = sha(data)
			if rt.Secrets == nil {
				b.unknown = spec.ErrNoKey
				return b
			}
			plain, err := rt.Secrets.DecryptFile(d.Source, data)
			if errors.Is(err, spec.ErrNoKey) {
				b.unknown = err
				return b
			}
			if err != nil {
				b.err = fmt.Errorf("decrypt %s: %w", d.Key, err)
				return b
			}
			raw = plain
		}
	}
	if d.Method == MethodSymlink {
		return b
	}
	if d.Method == MethodTemplate {
		if e.Content == "" && !sops {
			b.sourceSHA = sha(raw)
		}
		out, sensitive, err := render(rt, d.Key, raw)
		if errors.Is(err, spec.ErrNoKey) {
			b.sensitive, b.unknown = true, err
			return b
		}
		if err != nil {
			b.err = err
			return b
		}
		if sensitive && !b.sensitive {
			if mk, err := maskTemplate(rt, d.Key, raw); err == nil {
				b.mask = mk
			}
		}
		raw = out
		b.sensitive = b.sensitive || sensitive
	}
	b.data = raw
	if b.sensitive && rt.Secrets != nil {
		rt.Secrets.AddSensitive(string(raw))
	}
	return b
}

func render(rt *modules.Runtime, name string, src []byte) ([]byte, bool, error) {
	sensitive := false
	var noKey error
	var vars, secrets map[string]string
	if rt.Spec != nil {
		vars, secrets = rt.Spec.Vars, rt.Spec.Secrets
	}
	funcs := template.FuncMap{
		"secret": func(n string) (string, error) {
			sensitive = true
			v, ok := secrets[n]
			if !ok {
				return "", fmt.Errorf("unknown secret %q", n)
			}
			if strings.HasPrefix(v, "ENC[") {
				noKey = fmt.Errorf("%w: secret %q is encrypted", spec.ErrNoKey, n)
				return "", noKey
			}
			if rt.Secrets != nil {
				rt.Secrets.AddSensitive(v)
			}
			return v, nil
		},
		"env": os.Getenv,
	}
	t, err := template.New(name).Option("missingkey=error").Funcs(funcs).Parse(string(src))
	if err != nil {
		return nil, false, err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, map[string]any{"Vars": vars, "Facts": rt.Facts, "Env": envMap()}); err != nil {
		if noKey != nil {
			return nil, true, noKey
		}
		return nil, sensitive, err
	}
	out := buf.Bytes()
	if !sensitive && rt.Spec != nil {
		for _, e := range entries(rt.Spec.Tree.Get("vars")) {
			if v := vars[e.Key]; v != "" && e.Value.AnySensitive() && bytes.Contains(out, []byte(v)) {
				sensitive = true
				break
			}
		}
	}
	return out, sensitive, nil
}

func envMap() map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

func entries(n *ytree.Node) []*ytree.Entry {
	if n == nil {
		return nil
	}
	return n.Entries
}
