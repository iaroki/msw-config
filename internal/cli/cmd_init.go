package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"
	"github.com/spf13/cobra"

	"msw/internal/app"
	"msw/internal/config"
	"msw/internal/schema"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

const yamllintConfig = `---
ignore: |
  bin/
  dist/

rules:
  braces:
    max-spaces-inside: 70
  brackets:
    forbid: "non-empty"
  colons: "enable"
  commas: "disable"
  comments:
    # sops writes encrypted comments as "#ENC[...]", without the space this rule requires
    ignore: |
      *.sops.yaml
  comments-indentation: "disable"
  document-end: "disable"
  document-start: "enable"
  empty-lines: "enable"
  empty-values: "disable"
  hyphens: "enable"
  indentation: "enable"
  key-duplicates: "enable"
  key-ordering: "disable"
  line-length:
    max: 210
  new-line-at-end-of-file: "enable"
  new-lines: "enable"
  octal-values: "enable"
  quoted-strings:
    quote-type: "double"
  trailing-spaces: "enable"
  truthy:
    allowed-values:
      - "true"
      - "false"
    check-keys: false
`

const agePlaceholder = "REPLACE-WITH-YOUR-age1-PUBLIC-KEY"

type scaffoldFile struct {
	rel  string
	data []byte
}

func newInitCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "init [dir]",
		Short: "Scaffold a spec repo: a spec for this machine, layers/, files/, .yamllint, .sops.yaml, msw.yaml, schema",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			dir, err := filepath.Abs(config.ExpandPath(dir))
			if err != nil {
				return err
			}
			r, err := app.UserConfig(g.f)
			if err != nil {
				return err
			}
			f := g.facts(cmd)
			host := specFileName(f.Hostname)
			keys := findAgeKeys(r.Config.Secrets.SopsAgeKeyFile)
			stateEncrypt := r.Config.State.Encrypt
			sch, err := schema.Generate()
			if err != nil {
				return err
			}
			files := []scaffoldFile{
				{host + ".yaml", yamlout.MarshalDoc(yamlout.Doc{Pre: schemaModeline("msw.schema.json"), Root: specScaffold(host, f, "layers/base.yaml")})},
				{"layers/base.yaml", yamlout.MarshalDoc(yamlout.Doc{Pre: schemaModeline("../msw.schema.json"), Root: baseLayer()})},
				{"files/.gitkeep", nil},
				{".yamllint", []byte(yamllintConfig)},
				{".sops.yaml", yamlout.Marshal(sopsConfigTree(keys.Recipients, stateEncrypt))},
				{"msw.yaml", yamlout.Marshal(repoConfigTree(stateEncrypt))},
				{"msw.schema.json", append(sch, '\n')},
				{".gitignore", []byte("# Decrypted output (msw decrypt -o, msw render --decrypt -o)\n*.decrypted.*\n")},
			}
			w := cmd.OutOrStdout()
			for _, sf := range files {
				p := filepath.Join(dir, filepath.FromSlash(sf.rel))
				if _, err := os.Lstat(p); err == nil {
					fmt.Fprintf(w, "skip    %s (already exists)\n", sf.rel)
					continue
				}
				if err := state.WriteAtomic(p, sf.data, 0o644); err != nil {
					return err
				}
				fmt.Fprintf(w, "create  %s\n", sf.rel)
			}
			if len(keys.Recipients) == 0 {
				key := sopsAgeKeyFile()
				fmt.Fprintf(w, "note: no age key found; create one with: mkdir -p %q && age-keygen -o %q\nthen replace %s in .sops.yaml\n", filepath.Dir(key), key, agePlaceholder)
			} else {
				fmt.Fprintf(w, "age recipients from %s\n", keys.Source)
			}
			fmt.Fprintf(w, "Next: msw plan -s %s\n", filepath.Join(dir, host+".yaml"))
			return nil
		},
	}
}

func specFileName(hostname string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(hostname) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-.")
	if s == "" {
		return "workstation"
	}
	return s
}

func baseLayer() *ytree.Node {
	t := ytree.NewMap()
	k := ytree.NewString(spec.KindLayer)
	k.HeadComment = []string{"Shared by every spec that includes it."}
	t.Set("kind", k)
	t.Set("version", ytree.NewInt(spec.SupportedVersion))
	return t
}

func sopsConfigTree(recipients []string, stateEncrypt bool) *ytree.Node {
	recips := strings.Join(recipients, ",")
	if recips == "" {
		recips = agePlaceholder
	}
	rule := func(re string) *ytree.Node {
		m := ytree.NewMap()
		m.Set("path_regex", ytree.NewString(re))
		return m
	}
	files := rule(`files/.*\.sops$`)
	files.Set("age", ytree.NewString(recips))
	specs := rule(`\.sops\.(yaml|json)$`)
	specs.Set("encrypted_regex", ytree.NewString("^(secrets|password|token|auth)$"))
	specs.Set("age", ytree.NewString(recips))
	rules := ytree.NewSeq()
	rules.Items = append(rules.Items, files, specs)
	if stateEncrypt {
		st := rule(`\.state\.yaml$`)
		st.Set("age", ytree.NewString(recips))
		rules.Items = append(rules.Items, st)
	} else {
		rules.HeadComment = []string{
			"With state.encrypt: true, add a rule for state files:",
			`  - path_regex: "\\.state\\.yaml$"`,
			`    age: "<the same recipients>"`,
		}
	}
	t := ytree.NewMap()
	t.Set("creation_rules", rules)
	return t
}

func repoConfigTree(stateEncrypt bool) *ytree.Node {
	t := ytree.NewMap()
	t.Set("kind", ytree.NewString(spec.KindConfig))
	t.Set("version", ytree.NewInt(1))
	lint := ytree.NewMap()
	lint.HeadComment = []string{"Shared policy for every machine using this repo; \"msw config show --origin\" explains each value."}
	lint.Set("enforce", ytree.NewString("warn"))
	lint.Set("config", ytree.NewString(".yamllint"))
	t.Set("lint", lint)
	sec := ytree.NewMap()
	sec.Set("require_encrypted", ytree.NewBool(true))
	t.Set("secrets", sec)
	st := ytree.NewMap()
	enc := ytree.NewBool(stateEncrypt)
	enc.LineComment = "true keeps *.state.yaml SOPS-encrypted (needs a .sops.yaml rule)"
	st.Set("encrypt", enc)
	t.Set("state", st)
	rm := ytree.NewMap()
	rm.Set("max_collateral", ytree.NewInt(5))
	rm.Set("protected", ytree.NewStrings("sudo", "systemd"))
	t.Set("removal", rm)
	return t
}

// sopsAgeKeyFile is the age key file sops reads by default. Unlike os.UserConfigDir, sops honours XDG_CONFIG_HOME on macOS.
func sopsAgeKeyFile() string {
	dir, err := os.UserConfigDir()
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		dir, err = x, nil
	}
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "sops", "age", "keys.txt")
}

type ageKeys struct {
	Source     string
	Recipients []string
}

// Secret keys are read only to derive their recipients.
func findAgeKeys(configured string) ageKeys {
	var cands []string
	if configured != "" {
		cands = append(cands, configured)
	}
	if p := os.Getenv("SOPS_AGE_KEY_FILE"); p != "" {
		cands = append(cands, p)
	}
	for _, p := range cands {
		if data, err := os.ReadFile(config.ExpandPath(p)); err == nil {
			if rs := ageRecipients(data); len(rs) > 0 {
				return ageKeys{Source: p, Recipients: rs}
			}
		}
	}
	if v := os.Getenv("SOPS_AGE_KEY"); v != "" {
		if rs := ageRecipients([]byte(v)); len(rs) > 0 {
			return ageKeys{Source: "SOPS_AGE_KEY", Recipients: rs}
		}
	}
	if p := sopsAgeKeyFile(); p != "" {
		if data, err := os.ReadFile(p); err == nil {
			if rs := ageRecipients(data); len(rs) > 0 {
				return ageKeys{Source: p, Recipients: rs}
			}
		}
	}
	return ageKeys{}
}

func ageRecipients(data []byte) []string {
	var out []string
	add := func(r string) {
		for _, x := range out {
			if x == r {
				return
			}
		}
		out = append(out, r)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#"):
			low := strings.ToLower(line)
			if strings.Contains(low, "public key:") || strings.Contains(low, "recipient:") {
				for f := range strings.FieldsSeq(line) {
					if strings.HasPrefix(f, "age1") {
						add(f)
					}
				}
			}
		case strings.HasPrefix(line, "AGE-SECRET-KEY-"):
			if id, err := age.ParseX25519Identity(line); err == nil {
				add(id.Recipient().String())
			}
		}
	}
	return out
}
