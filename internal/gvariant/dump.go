package gvariant

import (
	"fmt"
	"strings"
)

// ParseDump parses `dconf dump` output into section path ("/" for the dumped dir) -> key -> raw GVariant text.
func ParseDump(data []byte) (map[string]map[string]string, error) {
	out, err := parseKeyFile(data)
	if err != nil {
		return nil, fmt.Errorf("dconf dump %w", err)
	}
	return out, nil
}

// parseKeyFile parses GLib keyfile groups into group -> key -> raw value; a repeated group or key merges, and the last value wins.
func parseKeyFile(data []byte) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	var cur map[string]string
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || line[0] == '#':
		case line[0] == '[' && line[len(line)-1] == ']':
			sec := line[1 : len(line)-1]
			if out[sec] == nil {
				out[sec] = map[string]string{}
			}
			cur = out[sec]
		default:
			k, v, ok := strings.Cut(line, "=")
			k = strings.TrimSpace(k)
			if !ok || k == "" || cur == nil {
				return nil, fmt.Errorf("line %d: unexpected %q", i+1, line)
			}
			cur[k] = strings.TrimSpace(v)
		}
	}
	return out, nil
}
