package schema

import (
	"encoding/json"
	"strings"
	"testing"
)

func get(v any, path ...string) any {
	for _, p := range path {
		m, _ := v.(map[string]any)
		v = m[p]
	}
	return v
}

func TestGenerate(t *testing.T) {
	b, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"kind"`, `"packages"`, `"hold"`, `"dconf"`, `"method"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("schema lacks %s", want)
		}
	}
	if strings.Contains(string(b), `"Tree"`) || strings.Contains(string(b), `"Warnings"`) {
		t.Error("loader fields leaked into the schema")
	}
	for name, path := range map[string][]string{
		"services":      {"properties", "services", "additionalProperties"},
		"users":         {"properties", "users", "items"},
		"repos.apt":     {"properties", "repos", "properties", "apt", "additionalProperties"},
		"repos.dnf":     {"properties", "repos", "properties", "dnf", "additionalProperties"},
		"repos.release": {"properties", "repos", "properties", "release", "additionalProperties"},
	} {
		if get(m, append(path, "properties", "when")...) == nil {
			t.Errorf("%s entries lack when, which the loader accepts", name)
		}
	}
	full, _ := get(m, "properties", "packages", "properties", "system", "properties", "install", "items", "anyOf").([]any)
	if len(full) < 2 || get(full[1], "properties", "replaces") == nil || get(full[1], "properties", "exclude_packages") == nil || get(full[1], "properties", "weak_deps") == nil {
		t.Error("package items lack the dnf transaction options")
	}
	if get(m, "properties", "packages", "properties", "system", "properties", "install", "items", "anyOf") == nil {
		t.Error("package items need anyOf: a full form with string values also matches the per-distro form")
	}
	// Lists of numbers, nested lists for tuples and maps for dictionaries are all valid dconf values.
	if v, _ := get(m, "properties", "dconf", "additionalProperties", "additionalProperties").(map[string]any); v == nil || v["type"] != nil || v["oneOf"] != nil {
		t.Errorf("dconf value schema must accept any YAML value: %v", v)
	}
}
