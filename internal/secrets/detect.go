// Package secrets handles SOPS files: detection, in-process decryption,
// stable re-encryption of state, the sops CLI for authoring, HMAC and redaction.
package secrets

import (
	"bytes"
	"encoding/json"
	"strings"

	"msw/internal/ytree"
)

// Store formats, named as sops' --input-type and --output-type values.
const (
	FormatYAML   = "yaml"
	FormatJSON   = "json"
	FormatDotenv = "dotenv"
	FormatINI    = "ini"
	FormatBinary = "binary"
)

// FormatForPath returns the store format sops uses for a file name.
func FormatForPath(path string) string {
	switch {
	case strings.HasSuffix(path, ".yaml"), strings.HasSuffix(path, ".yml"):
		return FormatYAML
	case strings.HasSuffix(path, ".json"):
		return FormatJSON
	case strings.HasSuffix(path, ".env"):
		return FormatDotenv
	case strings.HasSuffix(path, ".ini"):
		return FormatINI
	}
	return FormatBinary
}

// IsSopsFile reports whether data is a SOPS file in the format its name implies.
func IsSopsFile(path string, data []byte) bool {
	if !bytes.Contains(data, []byte("sops")) {
		return false
	}
	switch FormatForPath(path) {
	case FormatYAML:
		return isSopsYAML(path, data)
	case FormatJSON:
		return isSopsJSON(data, false)
	case FormatDotenv:
		return isSopsDotenv(data)
	case FormatINI:
		return isSopsINI(data)
	}
	return isSopsJSON(data, true)
}

func isSopsYAML(path string, data []byte) bool {
	n, err := ytree.Parse(path, data)
	return err == nil && n.Get("sops").IsMap() && n.Get("sops").Get("mac") != nil
}

func isSopsJSON(data []byte, binary bool) bool {
	if t := bytes.TrimSpace(data); len(t) == 0 || t[0] != '{' {
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return false
	}
	var meta map[string]json.RawMessage
	if json.Unmarshal(top["sops"], &meta) != nil {
		return false
	}
	if _, ok := meta["mac"]; !ok {
		return false
	}
	if binary {
		_, ok := top["data"]
		return ok
	}
	return true
}

func isSopsDotenv(data []byte) bool {
	for line := range bytes.Lines(data) {
		if bytes.HasPrefix(line, []byte("sops_mac=")) {
			return true
		}
	}
	return false
}

func isSopsINI(data []byte) bool {
	in := false
	for l := range bytes.Lines(data) {
		line := strings.TrimSpace(string(l))
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			in = strings.TrimSpace(line[1:len(line)-1]) == "sops"
			continue
		}
		if k, _, ok := strings.Cut(line, "="); in && ok && strings.TrimSpace(k) == "mac" {
			return true
		}
	}
	return false
}
