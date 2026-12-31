// Package schema generates the JSON Schema for spec and layer files (yaml-language-server).
package schema

import (
	"encoding/json"
	"reflect"

	"github.com/invopop/jsonschema"
	orderedmap "github.com/pb33f/ordered-map/v2"

	"msw/internal/spec"
	"msw/internal/ytree"
)

func str() *jsonschema.Schema { return &jsonschema.Schema{Type: "string"} }

func strList() *jsonschema.Schema {
	return &jsonschema.Schema{Type: "array", Items: str()}
}

func props(kv ...any) *orderedmap.OrderedMap[string, *jsonschema.Schema] {
	m := orderedmap.New[string, *jsonschema.Schema]()
	for i := 0; i < len(kv); i += 2 {
		m.Set(kv[i].(string), kv[i+1].(*jsonschema.Schema))
	}
	return m
}

var whenSchema = &jsonschema.Schema{
	Type:        "object",
	Description: "Conditions: keys combine with AND, a list means OR, values are globs, ! negates",
	Properties: props(
		"os", condition(), "distro", condition(), "desktop", condition(), "hostname", condition(),
		"arch", condition(), "codename", condition(), "version", condition(), "user", condition(),
		"wsl", &jsonschema.Schema{Type: "boolean"},
		"spec", &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), strList()}, Description: "Spec being applied: its file name, the file name without .yaml, or its name"},
	),
	AdditionalProperties: jsonschema.FalseSchema,
}

func condition() *jsonschema.Schema {
	return &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), strList()}}
}

func perDistro() *jsonschema.Schema {
	return &jsonschema.Schema{Type: "object", Description: "Per-distro name: a map of distro to name, such as debian: \"7zip\" and fedora: \"p7zip-plugins\"", AdditionalProperties: str(), MinProperties: ptr(uint64(1))}
}

func ptr[T any](v T) *T { return &v }

// whenMarker types the when field added to entries that the loader filters by condition.
type whenMarker struct{}

func mapper(t reflect.Type) *jsonschema.Schema {
	switch t {
	case reflect.TypeFor[whenMarker]():
		return whenSchema
	case reflect.TypeFor[ytree.Node]():
		return &jsonschema.Schema{}
	case reflect.TypeFor[spec.PkgItem]():
		full := &jsonschema.Schema{Type: "object", Properties: props(
			"name", &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), perDistro()}},
			"version", &jsonschema.Schema{Type: "string", Description: "Exact version or glob; msw converges to it"},
			"hold", &jsonschema.Schema{Type: "boolean", Description: "Lock the package version"},
			"repo", str(), "source", &jsonschema.Schema{Type: "string", Description: "https URL of a .deb or .rpm"}, "sha256", str(),
			"kind", &jsonschema.Schema{Type: "string", Enum: []any{"formula", "cask"}},
			"branch", str(), "commit", str(), "remote", str(), "args", strList(),
			"replaces", &jsonschema.Schema{Type: "array", Items: str(), Description: "dnf: packages this one replaces, by exact name or glob; the first plain name is swapped out with dnf swap --allowerasing"},
			"weak_deps", &jsonschema.Schema{Type: "boolean", Description: "dnf: install weak dependencies (install_weak_deps)"},
			"exclude_packages", &jsonschema.Schema{Type: "array", Items: str(), Description: "dnf: packages to leave out of this transaction (--exclude)"},
			"requires", strList(), "when", whenSchema,
		), Required: []string{"name"}, AdditionalProperties: jsonschema.FalseSchema}
		return &jsonschema.Schema{AnyOf: []*jsonschema.Schema{str(), full, perDistro()}}
	case reflect.TypeFor[spec.GroupItem]():
		full := &jsonschema.Schema{Type: "object", Properties: props("name", str(), "requires", strList(), "when", whenSchema), Required: []string{"name"}, AdditionalProperties: jsonschema.FalseSchema}
		return &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), full}}
	case reflect.TypeFor[spec.FileEntry]():
		full := &jsonschema.Schema{Type: "object", Properties: props(
			"dest", str(), "method", &jsonschema.Schema{Type: "string", Enum: []any{"copy", "symlink", "template"}},
			"mode", &jsonschema.Schema{Type: "string", Pattern: "^0?[0-7]{3,4}$"}, "owner", str(), "group", str(),
			"decrypt", &jsonschema.Schema{Type: "string", Enum: []any{"sops", "none"}}, "on_change", str(), "content", str(),
			"ignore", strList(), "requires", strList(), "when", whenSchema,
		), Required: []string{"dest"}, AdditionalProperties: jsonschema.FalseSchema}
		return &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), full}}
	case reflect.TypeFor[spec.Secret]():
		ref := &jsonschema.Schema{Type: "object", Description: "A secret read from a password store", Properties: props(
			"pass", &jsonschema.Schema{Type: "string", Description: "pass entry; the first line by default"},
			"passage", &jsonschema.Schema{Type: "string", Description: "passage entry; the first line by default"},
			"line", &jsonschema.Schema{Type: "integer", Minimum: json.Number("1"), Description: "Line number to read instead of the first"},
			"field", &jsonschema.Schema{Type: "string", Description: "Read the value of a \"field: value\" line"},
		), AdditionalProperties: jsonschema.FalseSchema}
		return &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), ref}}
	case reflect.TypeFor[spec.Script]():
		full := &jsonschema.Schema{Type: "object", Properties: props(
			"run", &jsonschema.Schema{Type: "string", Description: "Script body"},
			"run_file", &jsonschema.Schema{Type: "string", Description: "Script file, relative to the declaring file"},
			"shell", &jsonschema.Schema{Type: "string", Description: "Interpreter; default sh"},
			"creates", &jsonschema.Schema{Type: "string", Description: "Skip the run while this path exists"},
			"unless", &jsonschema.Schema{Type: "string", Description: "Read-only check command; skip the run while it succeeds"},
			"undo", &jsonschema.Schema{Type: "string", Description: "Command run when the entry is removed"},
			"watch", &jsonschema.Schema{Type: "array", Items: str(), Description: "Files whose content changes re-run the script"},
			"env", &jsonschema.Schema{Type: "object", AdditionalProperties: str()},
			"sudo", &jsonschema.Schema{Type: "boolean"},
			"onchange", &jsonschema.Schema{Type: "boolean", Description: "Re-run when the script or watched files change; default true"},
			"dir", str(),
			"timeout", &jsonschema.Schema{Type: "integer", Minimum: json.Number("0"), Description: "Seconds; 0 means no limit"},
			"requires", strList(), "when", whenSchema,
		), AdditionalProperties: jsonschema.FalseSchema}
		return &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), full}}
	case reflect.TypeFor[spec.GitRepo]():
		full := &jsonschema.Schema{Type: "object", Properties: props(
			"repo", str(),
			"ref", &jsonschema.Schema{Type: "string", Description: "Tag or commit to pin, or a branch that msw update fast-forwards"},
			"depth", &jsonschema.Schema{Type: "integer", Minimum: json.Number("0")},
			"submodules", &jsonschema.Schema{Type: "boolean"},
			"requires", strList(), "when", whenSchema,
		), Required: []string{"repo"}, AdditionalProperties: jsonschema.FalseSchema}
		return &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), full}}
	case reflect.TypeFor[spec.EditLine]():
		full := &jsonschema.Schema{Type: "object", Properties: props(
			"line", str(), "match", &jsonschema.Schema{Type: "string", Description: "Regexp; the first matching line is replaced"},
		), Required: []string{"line"}, AdditionalProperties: jsonschema.FalseSchema}
		return &jsonschema.Schema{OneOf: []*jsonschema.Schema{str(), full}}
	}
	return nil
}

func whenField(t reflect.Type) []reflect.StructField {
	switch t {
	case reflect.TypeFor[spec.User](), reflect.TypeFor[spec.Service](), reflect.TypeFor[spec.AptRepo](), reflect.TypeFor[spec.DnfRepo](), reflect.TypeFor[spec.ReleaseRepo](),
		reflect.TypeFor[spec.Download](), reflect.TypeFor[spec.Edit]():
		return []reflect.StructField{{Name: "When", Type: reflect.TypeFor[whenMarker](), Tag: `json:"when,omitempty"`}}
	}
	return nil
}

// Generate returns the schema document.
func Generate() ([]byte, error) {
	r := &jsonschema.Reflector{Mapper: mapper, AdditionalFields: whenField, RequiredFromJSONSchemaTags: true, DoNotReference: true, ExpandedStruct: true}
	s := r.Reflect(&spec.Spec{})
	s.ID = "https://msw.local/msw.schema.json"
	s.Title = "msw spec or layer"
	p := s.Properties
	p.Set("kind", &jsonschema.Schema{Type: "string", Enum: []any{"spec", "layer"}})
	p.Set("version", &jsonschema.Schema{Type: "integer", Const: 1})
	p.Set("match", whenSchema)
	p.Set("when", whenSchema)
	p.Set("include", &jsonschema.Schema{Type: "array", Items: &jsonschema.Schema{OneOf: []*jsonschema.Schema{
		str(),
		{Type: "object", Properties: props("path", str(), "when", whenSchema), Required: []string{"path"}, AdditionalProperties: jsonschema.FalseSchema},
	}}})
	p.Set("settings", &jsonschema.Schema{Type: "object", Description: "msw settings (removal, packages, brew, apply, state, secrets, skip)"})
	p.Set("dconf", &jsonschema.Schema{Type: "object", AdditionalProperties: &jsonschema.Schema{Type: "object", AdditionalProperties: &jsonschema.Schema{
		Description: "GVariant value: a YAML scalar, list (array or tuple) or map (dictionary), or a map with only gvariant: \"...\" for raw text; the GSettings schema type decides the encoding",
	}}})
	block := &jsonschema.Schema{Type: "object", Description: "Sections that apply only when the block's when holds", Properties: props("when", whenSchema), Required: []string{"when"}, AdditionalProperties: jsonschema.FalseSchema}
	for _, k := range spec.BlockKeys {
		if v, ok := p.Get(k); ok {
			block.Properties.Set(k, v)
		}
	}
	p.Set("blocks", &jsonschema.Schema{Type: "array", Items: block})
	s.Required = []string{"kind", "version"}
	return json.MarshalIndent(s, "", "  ")
}
