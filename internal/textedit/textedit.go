// Package textedit edits ini, kv, toml and json files, and marked blocks and lines of any text, changing only the bytes it must.
package textedit

import (
	"errors"
	"fmt"
	"strings"

	"msw/internal/ytree"
)

type Format string

const (
	INI  Format = "ini"
	KV   Format = "kv"
	TOML Format = "toml"
	JSON Format = "json"
	Text Format = "text"
)

type Options struct {
	Separator    string
	IgnoreCase   bool
	Occurrence   string
	InsertBefore string
	Comment      string
}

type Doc interface {
	Get(path []string) (raw string, ok bool)
	Set(path []string, v *ytree.Node) error
	Unset(path []string) error
	Bytes() []byte
}

func Parse(f Format, data []byte, o Options) (Doc, error) {
	switch f {
	case INI, KV:
		return parseLineDoc(f, string(data), o)
	case TOML:
		return parseTOML(string(data))
	case JSON:
		return parseJSON(string(data))
	case Text:
		return textDoc(data), nil
	}
	return nil, fmt.Errorf("unknown edit format %q", f)
}

func Equal(f Format, raw string, v *ytree.Node) bool {
	switch f {
	case JSON:
		return jsonEqual(raw, v)
	case TOML:
		return tomlEqual(raw, v)
	}
	s, err := renderScalar(v)
	return err == nil && strings.TrimSpace(raw) == s
}

func Render(f Format, v *ytree.Node) (string, error) {
	switch f {
	case JSON:
		var b strings.Builder
		if err := encodeJSON(&b, v, "", jsonStyle{mode: jsonCompact}); err != nil {
			return "", err
		}
		return b.String(), nil
	case TOML:
		return tomlValue(v)
	case INI, KV, Text:
		return renderScalar(v)
	}
	return "", fmt.Errorf("unknown edit format %q", f)
}

type textDoc []byte

var errTextKeys = errors.New("format text has no keys; use lines or blocks")

func (textDoc) Get([]string) (string, bool)     { return "", false }
func (textDoc) Set([]string, *ytree.Node) error { return errTextKeys }
func (textDoc) Unset([]string) error            { return errTextKeys }
func (d textDoc) Bytes() []byte                 { return []byte(d) }

func renderScalar(v *ytree.Node) (string, error) {
	if v.IsNull() {
		return "", nil
	}
	if !v.IsScalar() {
		return "", fmt.Errorf("expected a scalar, got %s", v.KindName())
	}
	s := v.Value
	if strings.ContainsAny(s, "\r\n") {
		return "", errors.New("value must not contain a newline")
	}
	if v.IsString() && s != strings.TrimSpace(s) {
		return `"` + s + `"`, nil
	}
	return s, nil
}

func eolOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i > 0 && s[i-1] == '\r' {
		return "\r\n"
	}
	return "\n"
}

func pathText(path []string) string { return strings.Join(path, ".") }

func samePath(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasPrefix(path, prefix []string) bool {
	return len(prefix) <= len(path) && samePath(path[:len(prefix)], prefix)
}

// RawNode turns a raw value from Get back into a node, so Set can put it back.
func RawNode(f Format, raw string) (*ytree.Node, error) {
	switch f {
	case JSON:
		return ytree.Parse("value.json", []byte(raw))
	case TOML:
		v, err := parseTOMLValue(raw)
		if err != nil {
			return nil, err
		}
		return ytree.FromValue(v), nil
	}
	return ytree.NewString(raw), nil
}
