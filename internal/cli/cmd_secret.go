package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"msw/internal/app"
	"msw/internal/config"
	"msw/internal/secrets"
	"msw/internal/spec"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

func newDecryptCmd(g *globals) *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "decrypt <file|url>",
		Short: "Decrypt a spec, layer or SOPS file in-process, in its original format",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			h, _, err := g.hooksFor(cmd)
			if err != nil {
				return err
			}
			locs, err := h.Resolver.Resolve(cmd.Context(), nil, args[0])
			if err != nil {
				return err
			}
			if len(locs) != 1 {
				return fmt.Errorf("%s: expected one file, found %d", args[0], len(locs))
			}
			path, display := locs[0].Path, locs[0].Display
			if locs[0].Remote == nil {
				display = args[0]
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !secrets.IsSopsFile(path, data) {
				return fmt.Errorf("%s is not a SOPS file", display)
			}
			plain, err := h.Decryptor.Decrypt(path, data)
			if err != nil {
				return fmt.Errorf("%s: %w", display, err)
			}
			if secrets.FormatForPath(path) == secrets.FormatYAML {
				if plain, err = restyleYAML(display, plain); err != nil {
					return err
				}
			}
			return writeOutput(cmd, out, plain, true)
		},
	}
	cmd.Flags().StringVarP(&out, "out", "o", "", "write to a file (mode 0600)")
	return cmd
}

func restyleYAML(name string, data []byte) ([]byte, error) {
	if out, err := yamlout.Format(data, yamlout.FmtOptions{StyleOnly: true}); err == nil {
		return out, nil
	}
	t, err := ytree.Parse(name, data)
	if err != nil {
		return nil, err
	}
	return yamlout.Marshal(t), nil
}

// Style-only: values and their order stay, so the SOPS MAC stays valid.
func styleSopsFile(cmd *cobra.Command, path string) error {
	if secrets.FormatForPath(path) != secrets.FormatYAML {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out, err := yamlout.Format(data, yamlout.FmtOptions{StyleOnly: true})
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s keeps the sops YAML style: %v\n", path, err)
		return nil
	}
	if bytes.Equal(out, data) {
		return nil
	}
	return rewrite(path, out)
}

// sopsTool runs the sops CLI and, with lint.fmt_after_write, restyles the files it writes.
type sopsTool struct {
	*secrets.CLI
	restyle bool
}

// sopsCLI is configured by the user config and the msw.yaml of the repo that holds dir.
func sopsCLI(g *globals, dir string) (*sopsTool, error) {
	r, err := app.ConfigAt(g.f, dir)
	if err != nil {
		return nil, err
	}
	b, err := r.Config.ResolveBinary("sops", os.Getenv)
	if err != nil {
		return nil, fmt.Errorf("%w; install sops (for example \"brew install sops\") or set binaries.sops", err)
	}
	c := &secrets.CLI{Bin: b.Path}
	if k := r.Config.Secrets.SopsAgeKeyFile; k != "" {
		c.Env = append(c.Env, "SOPS_AGE_KEY_FILE="+config.ExpandPath(k))
	}
	return &sopsTool{CLI: c, restyle: r.Config.Lint.FmtAfterWrite}, nil
}

func (t *sopsTool) style(cmd *cobra.Command, path string) error {
	if !t.restyle {
		return nil
	}
	return styleSopsFile(cmd, path)
}

func newSecretCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "secret", Short: "Author SOPS-encrypted files (delegates to the sops CLI)"}
	var inPlace bool
	encrypt := &cobra.Command{
		Use:   "encrypt <file>",
		Short: "Encrypt a file with the repo .sops.yaml rules",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			file := args[0]
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			if secrets.IsSopsFile(file, data) {
				return fmt.Errorf("%s is already SOPS-encrypted", file)
			}
			c, err := sopsCLI(g, filepath.Dir(file))
			if err != nil {
				return err
			}
			out, err := c.Encrypt(cmd.Context(), file, inPlace)
			if err != nil {
				return err
			}
			if inPlace {
				if err := c.style(cmd, file); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Encrypted %s\n", file)
				return nil
			}
			if c.restyle && secrets.FormatForPath(file) == secrets.FormatYAML {
				if styled, err := yamlout.Format(out, yamlout.FmtOptions{StyleOnly: true}); err == nil {
					out = styled
				}
			}
			_, err = cmd.OutOrStdout().Write(out)
			return err
		},
	}
	encrypt.Flags().BoolVar(&inPlace, "in-place", false, "replace the file instead of printing the result")
	edit := &cobra.Command{
		Use:   "edit <file>",
		Short: "Edit a SOPS file in $EDITOR (sops edit)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := sopsCLI(g, filepath.Dir(args[0]))
			if err != nil {
				return err
			}
			c.Stdin, c.Stdout, c.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
			if err := c.Edit(cmd.Context(), args[0]); err != nil {
				return err
			}
			return c.style(cmd, args[0])
		},
	}
	set := &cobra.Command{
		Use:   "set <file> <name>",
		Short: "Store one secret; the value is read without echo, or from stdin",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			file, name := args[0], args[1]
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			if !secrets.IsSopsFile(file, data) {
				return fmt.Errorf("%s is not SOPS-encrypted; run \"msw secret encrypt --in-place %s\" first", file, file)
			}
			keyPath, label := secretKeyPath(file, data, name)
			value, err := readSecretValue(cmd, label)
			if err != nil {
				return err
			}
			c, err := sopsCLI(g, filepath.Dir(file))
			if err != nil {
				return err
			}
			if err := c.Set(cmd.Context(), file, keyPath, value); err != nil {
				return err
			}
			if err := c.style(cmd, file); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Set %s in %s\n", label, file)
			return nil
		},
	}
	rotate := &cobra.Command{
		Use:   "rotate [files]",
		Short: "Re-encrypt with a new data key (default: every SOPS file in the spec closure)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return eachSopsFile(g, cmd, args, "rotated", func(c *sopsTool, ctx context.Context, f string) error { return c.Rotate(ctx, f) })
		},
	}
	updatekeys := &cobra.Command{
		Use:   "updatekeys [files]",
		Short: "Apply recipient changes from .sops.yaml (default: every SOPS file in the spec closure)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return eachSopsFile(g, cmd, args, "updated keys of", func(c *sopsTool, ctx context.Context, f string) error { return c.UpdateKeys(ctx, f) })
		},
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "SOPS files in the spec closure and their encrypted key paths, never values",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.open(cmd, false)
			if err != nil {
				return err
			}
			defer s.Close()
			files, err := sopsClosure(s)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			var refs []string
			for _, name := range slices.Sorted(maps.Keys(s.Spec.Secrets)) {
				if sec := s.Spec.Secrets[name]; sec.IsRef() {
					refs = append(refs, fmt.Sprintf("  secrets.%s (%s: %s)", name, sec.Backend(), sec.Path()))
				}
			}
			if len(refs) > 0 {
				fmt.Fprintln(w, "Password store references:")
				fmt.Fprintln(w, strings.Join(refs, "\n"))
			}
			if len(files) == 0 {
				if len(refs) == 0 {
					fmt.Fprintln(w, "No SOPS files in the spec closure.")
				}
				return nil
			}
			for _, f := range files {
				data, err := os.ReadFile(f.Path)
				if err != nil {
					return err
				}
				format := secrets.FormatForPath(f.Path)
				if format == secrets.FormatBinary {
					fmt.Fprintf(w, "%s (binary, whole file)\n", f.Display)
					continue
				}
				paths := encryptedKeyPaths(f.Path, data)
				fmt.Fprintf(w, "%s (%s)\n", f.Display, format)
				if len(paths) == 0 {
					fmt.Fprintln(w, "  (no encrypted values)")
				}
				for _, p := range paths {
					fmt.Fprintln(w, "  "+p)
				}
			}
			return nil
		},
	}
	check := &cobra.Command{
		Use:   "check [files]",
		Short: "Fail when a file matched by a .sops.yaml rule is not encrypted, or secrets: holds plaintext",
		Long:  "Checks every file in the repo (or only the given files, as a pre-commit hook passes them): each file matched by a .sops.yaml creation rule must be SOPS-encrypted, and no spec or layer may hold a plaintext secrets: value.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSecretCheck(g, cmd, args)
		},
	}
	cmd.AddCommand(encrypt, edit, set, rotate, updatekeys, list, check)
	return cmd
}

func secretKeyPath(file string, data []byte, name string) (keyPath, label string) {
	if strings.HasPrefix(name, "[") {
		return name, name
	}
	if secrets.FormatForPath(file) == secrets.FormatYAML {
		if t, err := ytree.Parse(file, data); err == nil {
			kind := ""
			if k := t.Get("kind"); k.IsScalar() {
				kind = k.Value
			}
			if t.Get("secrets") != nil || kind == spec.KindSpec || kind == spec.KindLayer {
				return secrets.SopsKeyPath("secrets", name), "secrets." + name
			}
		}
	}
	return secrets.SopsKeyPath(name), name
}

func readSecretValue(cmd *cobra.Command, label string) ([]byte, error) {
	in := cmd.InOrStdin()
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprintf(cmd.ErrOrStderr(), "Value for %s: ", label)
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(cmd.ErrOrStderr())
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			return nil, errors.New("empty value; nothing stored")
		}
		return b, nil
	}
	b, err := io.ReadAll(in)
	if err != nil {
		return nil, err
	}
	b = bytes.TrimSuffix(b, []byte("\n"))
	b = bytes.TrimSuffix(b, []byte("\r"))
	if len(b) == 0 {
		return nil, errors.New("empty value on stdin; nothing stored")
	}
	return b, nil
}

func eachSopsFile(g *globals, cmd *cobra.Command, args []string, verb string, fn func(*sopsTool, context.Context, string) error) error {
	var files []sopsFileRef
	if len(args) > 0 {
		for _, a := range args {
			files = append(files, sopsFileRef{Path: a, Display: a})
		}
	} else {
		s, err := g.open(cmd, false)
		if err != nil {
			return err
		}
		files, err = sopsClosure(s)
		s.Close()
		if err != nil {
			return err
		}
		if len(files) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No SOPS files in the spec closure.")
			return nil
		}
	}
	c, err := sopsCLI(g, filepath.Dir(files[0].Path))
	if err != nil {
		return err
	}
	failed := 0
	for _, f := range files {
		if f.Remote {
			fmt.Fprintf(cmd.ErrOrStderr(), "skip %s: remote file\n", f.Display)
			continue
		}
		if err := fn(c, cmd.Context(), f.Path); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", f.Display, err)
			failed++
			continue
		}
		if err := c.style(cmd, f.Path); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", f.Display, err)
			failed++
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", verb, f.Display)
	}
	if failed > 0 {
		return &ExitError{Code: 1, Err: fmt.Errorf("%d of %d file(s) failed", failed, len(files))}
	}
	return nil
}

type sopsFileRef struct {
	Path    string
	Display string
	Remote  bool
}

func sopsClosure(s *app.Session) ([]sopsFileRef, error) {
	seen := map[string]bool{}
	var out []sopsFileRef
	add := func(path, display string, remote bool) {
		if !seen[path] {
			seen[path] = true
			out = append(out, sopsFileRef{Path: path, Display: display, Remote: remote})
		}
	}
	var walk func(f *spec.File)
	walk = func(f *spec.File) {
		if f == nil || seen["file:"+f.Loc.Path] {
			return
		}
		seen["file:"+f.Loc.Path] = true
		if f.Sops {
			add(f.Loc.Path, f.Loc.Display, f.Loc.Remote != nil)
		}
		for _, c := range f.Includes {
			walk(c)
		}
	}
	walk(s.Spec.Root)
	for _, f := range s.Spec.Loaded {
		walk(f)
	}
	keys := make([]string, 0, len(s.Spec.Sources))
	for k := range s.Spec.Sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		loc := s.Spec.Sources[k]
		st, err := os.Stat(loc.Path)
		if err != nil {
			continue
		}
		if !st.IsDir() {
			if data, err := os.ReadFile(loc.Path); err == nil && secrets.IsSopsFile(loc.Path, data) {
				add(loc.Path, strings.TrimSuffix(loc.Display, "/"), loc.Remote != nil)
			}
			continue
		}
		err = filepath.WalkDir(loc.Path, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if secrets.IsSopsFile(p, data) {
				rel, _ := filepath.Rel(loc.Path, p)
				add(p, strings.TrimSuffix(loc.Display, "/")+"/"+filepath.ToSlash(rel), loc.Remote != nil)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func encryptedKeyPaths(path string, data []byte) []string {
	var out []string
	switch secrets.FormatForPath(path) {
	case secrets.FormatYAML, secrets.FormatJSON:
		t, err := ytree.Parse(path, data)
		if err != nil {
			return nil
		}
		for _, p := range spec.EncPaths(t) {
			out = append(out, strings.Join(p, "."))
		}
	case secrets.FormatDotenv:
		for line := range bytes.Lines(data) {
			k, v, ok := strings.Cut(strings.TrimSpace(string(line)), "=")
			if ok && strings.HasPrefix(v, "ENC[") && !strings.HasPrefix(k, "sops_") {
				out = append(out, k)
			}
		}
	case secrets.FormatINI:
		section := ""
		for line := range bytes.Lines(data) {
			l := strings.TrimSpace(string(line))
			if strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") {
				section = strings.TrimSpace(l[1 : len(l)-1])
				continue
			}
			k, v, ok := strings.Cut(l, "=")
			if ok && section != "sops" && strings.HasPrefix(strings.TrimSpace(v), "ENC[") {
				out = append(out, section+"."+strings.TrimSpace(k))
			}
		}
	}
	return out
}

type sopsRule struct {
	re  *regexp.Regexp
	raw string
}

func loadSopsRules(path string) ([]sopsRule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	t, err := ytree.Parse(path, data)
	if err != nil {
		return nil, err
	}
	cr := t.Get("creation_rules")
	if cr == nil {
		return nil, nil
	}
	if !cr.IsSeq() {
		return nil, fmt.Errorf("%s: creation_rules: expected a list", path)
	}
	var out []sopsRule
	for _, it := range cr.Items {
		pr := it.Get("path_regex")
		if pr == nil || !pr.IsScalar() || pr.Value == "" {
			out = append(out, sopsRule{})
			continue
		}
		re, err := regexp.Compile(pr.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: path_regex %q: %w", path, pr.Value, err)
		}
		out = append(out, sopsRule{re: re, raw: pr.Value})
	}
	return out, nil
}

// The first matching rule wins, as in sops; a catch-all rule (no path_regex) requires nothing.
func requiredBy(rules []sopsRule, rel string) (string, bool) {
	for _, r := range rules {
		if r.re == nil {
			return "", false
		}
		if r.re.MatchString(rel) {
			return r.raw, true
		}
	}
	return "", false
}

func runSecretCheck(g *globals, cmd *cobra.Command, args []string) error {
	start := repoStartDir(g)
	if localSpecArg(g) == "" {
		if wd, err := os.Getwd(); err == nil && gitRootOf(wd) != "" {
			start = wd
		}
	}
	root := gitRootOf(start)
	if root == "" {
		root = start
	}
	var files []string
	if len(args) > 0 {
		for _, a := range args {
			abs, err := filepath.Abs(a)
			if err != nil {
				return err
			}
			if st, err := os.Stat(abs); err == nil && st.Mode().IsRegular() {
				files = append(files, abs)
			}
		}
	} else {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == ".git" {
				return fs.SkipDir
			}
			if d.Type().IsRegular() {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	rulesOf := map[string][]sopsRule{}
	configFor := func(dir string) (string, []sopsRule, error) {
		for d := dir; ; d = filepath.Dir(d) {
			p := filepath.Join(d, ".sops.yaml")
			if rs, ok := rulesOf[p]; ok {
				return p, rs, nil
			}
			if _, err := os.Stat(p); err == nil {
				rs, err := loadSopsRules(p)
				if err != nil {
					return "", nil, err
				}
				rulesOf[p] = rs
				return p, rs, nil
			}
			if d == root || filepath.Dir(d) == d {
				return "", nil, nil
			}
		}
	}
	w := cmd.OutOrStdout()
	var problems []string
	matched := 0
	for _, f := range files {
		show, err := filepath.Rel(root, f)
		if err != nil || strings.HasPrefix(show, "..") {
			show = f
		}
		show = filepath.ToSlash(show)
		if filepath.Base(f) == ".sops.yaml" {
			continue
		}
		cfg, rules, err := configFor(filepath.Dir(f))
		if err != nil {
			return err
		}
		var data []byte
		read := func() ([]byte, error) {
			if data == nil {
				var err error
				if data, err = os.ReadFile(f); err != nil {
					return nil, err
				}
			}
			return data, nil
		}
		if cfg != "" {
			rel, _ := filepath.Rel(filepath.Dir(cfg), f)
			if re, ok := requiredBy(rules, filepath.ToSlash(rel)); ok {
				matched++
				b, err := read()
				if err != nil {
					return err
				}
				if !secrets.IsSopsFile(f, b) {
					problems = append(problems, fmt.Sprintf("%s: matches .sops.yaml rule %q but is not SOPS-encrypted", show, re))
				}
			}
		}
		if ext := filepath.Ext(f); (ext == ".yaml" || ext == ".yml") && !strings.HasSuffix(f, ".state.yaml") {
			b, err := read()
			if err != nil {
				return err
			}
			problems = append(problems, plaintextSecrets(show, b)...)
		}
	}
	for _, p := range problems {
		fmt.Fprintln(w, p)
	}
	if len(problems) > 0 {
		return &ExitError{Code: 1, Err: fmt.Errorf("secret check: %d problem(s)", len(problems))}
	}
	fmt.Fprintf(w, "secret check: ok (%d file(s) checked, %d matched by .sops.yaml rules)\n", len(files), matched)
	return nil
}

func plaintextSecrets(show string, data []byte) []string {
	t, err := ytree.Parse(show, data)
	if err != nil || !t.IsMap() {
		return nil
	}
	sec := t.Get("secrets")
	if !sec.IsMap() {
		return nil
	}
	if k := t.Get("kind"); k.IsScalar() && k.Value != spec.KindSpec && k.Value != spec.KindLayer && !strings.HasPrefix(k.Value, "ENC[") {
		return nil
	}
	var out []string
	for _, e := range sec.Entries {
		v := e.Value
		if v.IsNull() || (v.IsScalar() && (v.Value == "" || strings.HasPrefix(v.Value, "ENC["))) {
			continue
		}
		if v.IsMap() && (v.Get("pass") != nil || v.Get("passage") != nil) {
			continue
		}
		out = append(out, fmt.Sprintf("%s: secrets.%s is plaintext; encrypt it with \"msw secret encrypt\"", show, e.Key))
	}
	return out
}
