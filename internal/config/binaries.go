package config

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

var knownLocations = map[string][]string{
	"brew":     {"/opt/homebrew/bin/brew", "/usr/local/bin/brew", "/home/linuxbrew/.linuxbrew/bin/brew"},
	"sops":     {"/opt/homebrew/bin/sops", "/home/linuxbrew/.linuxbrew/bin/sops"},
	"yamllint": {"/opt/homebrew/bin/yamllint", "/home/linuxbrew/.linuxbrew/bin/yamllint"},
}

// Binary is a resolved executable and where its path came from.
type Binary struct {
	Name   string
	Path   string
	Origin string
}

// ResolveBinary finds an executable: MSW_BIN_<NAME>, then binaries.<name>, then PATH, then known locations.
func (c *Config) ResolveBinary(name string, getenv func(string) string) (Binary, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	env := "MSW_BIN_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	if p := getenv(env); p != "" {
		return checkExec(Binary{Name: name, Path: expand(p), Origin: "env " + env})
	}
	if p, ok := c.Binaries[name]; ok && p != "" {
		return checkExec(Binary{Name: name, Path: expand(p), Origin: "binaries." + name})
	}
	if p, err := exec.LookPath(name); err == nil {
		abs, _ := filepath.Abs(p)
		return Binary{Name: name, Path: abs, Origin: "PATH"}, nil
	}
	for _, p := range knownLocations[name] {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return Binary{Name: name, Path: p, Origin: "known location"}, nil
		}
	}
	return Binary{Name: name}, fmt.Errorf("%s not found in PATH", name)
}

// CheckBinaries verifies every configured override exists and is executable.
func (c *Config) CheckBinaries(getenv func(string) string) error {
	for _, name := range slices.Sorted(maps.Keys(c.Binaries)) {
		if _, err := c.ResolveBinary(name, getenv); err != nil {
			return err
		}
	}
	return nil
}

func checkExec(b Binary) (Binary, error) {
	st, err := os.Stat(b.Path)
	if err != nil {
		return b, fmt.Errorf("%s override %s (%s): %w", b.Name, b.Path, b.Origin, err)
	}
	if st.IsDir() || st.Mode()&0o111 == 0 {
		return b, fmt.Errorf("%s override %s (%s) is not executable", b.Name, b.Path, b.Origin)
	}
	return b, nil
}

func expand(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// ExpandPath expands ~/ in configured paths.
func ExpandPath(p string) string { return expand(p) }
