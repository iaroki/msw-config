// Package lint checks YAML files against a yamllint configuration, either with
// a built-in engine for a subset of yamllint's rules or by running yamllint.
package lint

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/goccy/go-yaml"
)

// Config is a parsed yamllint configuration.
type Config struct {
	rules  []*ruleConf
	ignore pathSpec
}

type ruleConf struct {
	id      string
	enabled bool
	level   string
	ignore  pathSpec
	opts    map[string]any
}

var ruleDefaults = map[string]map[string]any{
	"anchors":                 {"forbid-undeclared-aliases": true, "forbid-duplicated-anchors": false, "forbid-unused-anchors": false},
	"braces":                  {"forbid": false, "min-spaces-inside": 0, "max-spaces-inside": 0, "min-spaces-inside-empty": -1, "max-spaces-inside-empty": -1},
	"brackets":                {"forbid": false, "min-spaces-inside": 0, "max-spaces-inside": 0, "min-spaces-inside-empty": -1, "max-spaces-inside-empty": -1},
	"colons":                  {"max-spaces-before": 0, "max-spaces-after": 1},
	"commas":                  {"max-spaces-before": 0, "min-spaces-after": 1, "max-spaces-after": 1},
	"comments":                {"require-starting-space": true, "ignore-shebangs": true, "min-spaces-from-content": 2},
	"comments-indentation":    {},
	"document-end":            {"present": true},
	"document-start":          {"present": true},
	"empty-lines":             {"max": 2, "max-start": 0, "max-end": 0},
	"empty-values":            {"forbid-in-block-mappings": true, "forbid-in-flow-mappings": true, "forbid-in-block-sequences": true},
	"float-values":            {"require-numeral-before-decimal": false, "forbid-scientific-notation": false, "forbid-nan": false, "forbid-inf": false},
	"hyphens":                 {"max-spaces-after": 1},
	"indentation":             {"spaces": "consistent", "indent-sequences": true, "check-multi-line-strings": false},
	"key-duplicates":          {"forbid-duplicated-merge-keys": false},
	"key-ordering":            {"ignored-keys": []string{}},
	"line-length":             {"max": 80, "allow-non-breakable-words": true, "allow-non-breakable-inline-mappings": false},
	"new-line-at-end-of-file": {},
	"new-lines":               {"type": "unix"},
	"octal-values":            {"forbid-implicit-octal": true, "forbid-explicit-octal": true},
	"quoted-strings":          {"quote-type": "any", "required": true, "extra-required": []string{}, "extra-allowed": []string{}, "allow-quoted-quotes": false, "check-keys": false},
	"trailing-spaces":         {},
	"truthy":                  {"allowed-values": []string{"true", "false"}, "check-keys": true},
}

var truthyValues = []string{"YES", "Yes", "yes", "NO", "No", "no", "TRUE", "True", "true", "FALSE", "False", "false", "ON", "On", "on", "OFF", "Off", "off"}

var optionChoices = map[string][]any{
	"braces.forbid":                {false, true, "non-empty"},
	"brackets.forbid":              {false, true, "non-empty"},
	"indentation.spaces":           {"consistent"},
	"indentation.indent-sequences": {true, false, "whatever", "consistent"},
	"new-lines.type":               {"unix", "dos", "platform"},
	"quoted-strings.quote-type":    {"any", "single", "double"},
	"quoted-strings.required":      {true, false, "only-when-needed"},
}

const defaultConf = `
rules:
  anchors: enable
  braces: enable
  brackets: enable
  colons: enable
  commas: enable
  comments:
    level: warning
  comments-indentation:
    level: warning
  document-end: disable
  document-start:
    level: warning
  empty-lines: enable
  empty-values: disable
  float-values: disable
  hyphens: enable
  indentation: enable
  key-duplicates: enable
  key-ordering: disable
  line-length: enable
  new-line-at-end-of-file: enable
  new-lines: enable
  octal-values: disable
  quoted-strings: disable
  trailing-spaces: enable
  truthy:
    level: warning
`

const relaxedConf = `
extends: default
rules:
  braces:
    level: warning
    max-spaces-inside: 1
  brackets:
    level: warning
    max-spaces-inside: 1
  colons:
    level: warning
  commas:
    level: warning
  comments: disable
  comments-indentation: disable
  document-start: disable
  empty-lines:
    level: warning
  hyphens:
    level: warning
  indentation:
    level: warning
    indent-sequences: consistent
  line-length:
    level: warning
    allow-non-breakable-inline-mappings: true
  truthy: disable
`

// LoadConfig reads a yamllint configuration file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := parseConfig(data, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func parseConfig(data []byte, dir string) (*Config, error) {
	var raw any
	if err := yaml.UnmarshalWithOptions(data, &raw, yaml.UseOrderedMap()); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	top, ok := raw.(yaml.MapSlice)
	if !ok {
		return nil, errors.New("invalid config: not a dict")
	}
	c := &Config{}
	var (
		rules     yaml.MapSlice
		extends   string
		ignore    any
		hasIgnore bool
		fromFiles any
		hasFrom   bool
	)
	for _, it := range top {
		switch fmt.Sprint(it.Key) {
		case "rules":
			if it.Value != nil {
				if rules, ok = it.Value.(yaml.MapSlice); !ok {
					return nil, errors.New("invalid config: rules should be a dict")
				}
			}
		case "extends":
			if extends, ok = it.Value.(string); !ok {
				return nil, errors.New("invalid config: extends should be a string")
			}
		case "ignore":
			ignore, hasIgnore = it.Value, true
		case "ignore-from-file":
			fromFiles, hasFrom = it.Value, true
		}
	}
	child := make([]*ruleConf, 0, len(rules))
	for _, it := range rules {
		r, err := rawRule(fmt.Sprint(it.Key), it.Value, dir)
		if err != nil {
			return nil, err
		}
		child = append(child, r)
	}
	if extends != "" {
		base, err := loadBase(extends, dir)
		if err != nil {
			return nil, err
		}
		c.rules = base.rules
		for _, r := range child {
			i := slices.IndexFunc(c.rules, func(b *ruleConf) bool { return b.id == r.id })
			switch {
			case i < 0:
				c.rules = append(c.rules, r)
			case r.enabled && c.rules[i].enabled:
				b := c.rules[i]
				for k, v := range r.opts {
					b.opts[k] = v
				}
				if r.level != "" {
					b.level = r.level
				}
				if r.ignore != nil {
					b.ignore = r.ignore
				}
			default:
				c.rules[i] = r
			}
		}
		c.ignore = base.ignore
	} else {
		c.rules = child
	}
	var err error
	switch {
	case hasIgnore && hasFrom:
		return nil, errors.New("invalid config: ignore and ignore-from-file keys cannot be used together")
	case hasFrom:
		c.ignore, err = ignoreFromFiles(fromFiles, dir)
	case hasIgnore:
		c.ignore, err = ignorePatterns(ignore)
	}
	if err != nil {
		return nil, err
	}
	for _, r := range c.rules {
		if err := r.validate(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func loadBase(name, dir string) (*Config, error) {
	switch name {
	case "default":
		return parseConfig([]byte(defaultConf), "")
	case "relaxed":
		return parseConfig([]byte(relaxedConf), "")
	}
	if dir != "" && !filepath.IsAbs(name) {
		name = filepath.Join(dir, name)
	}
	return LoadConfig(name)
}

func rawRule(id string, v any, dir string) (*ruleConf, error) {
	if _, ok := ruleDefaults[id]; !ok {
		return nil, fmt.Errorf("invalid config: no such rule: %q", id)
	}
	r := &ruleConf{id: id, opts: map[string]any{}}
	switch v := v.(type) {
	case string:
		switch v {
		case "enable":
			r.enabled = true
			return r, nil
		case "disable":
			return r, nil
		}
	case yaml.MapSlice:
		r.enabled = true
		var ignore, from any
		var hasIgnore, hasFrom bool
		for _, it := range v {
			k := fmt.Sprint(it.Key)
			switch k {
			case "level":
				lv, _ := it.Value.(string)
				if lv != "error" && lv != "warning" {
					return nil, errors.New(`invalid config: level should be "error" or "warning"`)
				}
				r.level = lv
			case "ignore":
				ignore, hasIgnore = it.Value, true
			case "ignore-from-file":
				from, hasFrom = it.Value, true
			default:
				val, err := normalizeOpt(id, k, it.Value)
				if err != nil {
					return nil, err
				}
				r.opts[k] = val
			}
		}
		var err error
		switch {
		case hasFrom:
			r.ignore, err = ignoreFromFiles(from, dir)
		case hasIgnore:
			r.ignore, err = ignorePatterns(ignore)
		}
		if err != nil {
			return nil, err
		}
		return r, nil
	}
	return nil, fmt.Errorf(`invalid config: rule %q: should be either "enable", "disable" or a dict`, id)
}

func normalizeOpt(rule, key string, v any) (any, error) {
	def, ok := ruleDefaults[rule][key]
	if !ok {
		return nil, fmt.Errorf("invalid config: unknown option %q for rule %q", key, rule)
	}
	bad := fmt.Errorf("invalid config: option %q of %q has an invalid value %v", key, rule, v)
	switch x := v.(type) {
	case uint64:
		v = int(x)
	case int64:
		v = int(x)
	case float64:
		if x != float64(int(x)) {
			return nil, bad
		}
		v = int(x)
	case []any:
		list := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, bad
			}
			list = append(list, s)
		}
		v = list
	}
	if choices, ok := optionChoices[rule+"."+key]; ok {
		if _, isInt := v.(int); slices.Contains(choices, v) || isInt && rule == "indentation" && key == "spaces" {
			return v, nil
		}
		return nil, bad
	}
	if fmt.Sprintf("%T", v) != fmt.Sprintf("%T", def) {
		return nil, bad
	}
	if rule == "truthy" && key == "allowed-values" {
		for _, s := range v.([]string) {
			if !slices.Contains(truthyValues, s) {
				return nil, bad
			}
		}
	}
	return v, nil
}

func (r *ruleConf) validate() error {
	if !r.enabled {
		return nil
	}
	if r.level == "" {
		r.level = "error"
	}
	for k, v := range ruleDefaults[r.id] {
		if _, ok := r.opts[k]; !ok {
			if l, isList := v.([]string); isList {
				v = slices.Clone(l)
			}
			r.opts[k] = v
		}
	}
	if r.id == "quoted-strings" {
		req := r.opts["required"]
		extraReq, extraAllow := len(r.opts["extra-required"].([]string)), len(r.opts["extra-allowed"].([]string))
		switch {
		case req == true && extraAllow > 0:
			return errors.New(`invalid config: quoted-strings: cannot use both "required: true" and "extra-allowed"`)
		case req == true && extraReq > 0:
			return errors.New(`invalid config: quoted-strings: cannot use both "required: true" and "extra-required"`)
		case req == false && extraAllow > 0:
			return errors.New(`invalid config: quoted-strings: cannot use both "required: false" and "extra-allowed"`)
		}
	}
	return nil
}

func ignorePatterns(v any) (pathSpec, error) {
	switch v := v.(type) {
	case string:
		return compilePathSpec(strings.Split(v, "\n"))
	case []any:
		lines := make([]string, 0, len(v))
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				return nil, errors.New("invalid config: ignore should contain file patterns")
			}
			lines = append(lines, s)
		}
		return compilePathSpec(lines)
	}
	return nil, errors.New("invalid config: ignore should contain file patterns")
}

func ignoreFromFiles(v any, dir string) (pathSpec, error) {
	var files []string
	switch v := v.(type) {
	case string:
		files = []string{v}
	case []any:
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				return nil, errors.New("invalid config: ignore-from-file should contain filename(s), either as a list or string")
			}
			files = append(files, s)
		}
	default:
		return nil, errors.New("invalid config: ignore-from-file should contain filename(s), either as a list or string")
	}
	var lines []string
	for _, f := range files {
		if dir != "" && !filepath.IsAbs(f) {
			f = filepath.Join(dir, f)
		}
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(bytes.NewReader(data))
		for sc.Scan() {
			lines = append(lines, sc.Text())
		}
	}
	return compilePathSpec(lines)
}

// Ignored reports whether the configuration's ignore patterns exclude path.
func (c *Config) Ignored(path string) bool { return c.ignore.match(path) }

// Unsupported lists enabled rules that the built-in engine does not implement.
func (c *Config) Unsupported() []string {
	var out []string
	for _, r := range c.rules {
		if r.enabled && !implemented[r.id] {
			out = append(out, r.id)
		}
	}
	return out
}

func (c *Config) enabledRules(file string) []*ruleConf {
	var out []*ruleConf
	for _, r := range c.rules {
		if r.enabled && (file == "" || !r.ignore.match(file)) {
			out = append(out, r)
		}
	}
	return out
}
