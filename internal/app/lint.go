package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"msw/internal/config"
	"msw/internal/lint"
	"msw/internal/spec"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

// LintConfigPath finds lint.config relative to the spec repo.
func (s *Session) LintConfigPath() string {
	p := config.ExpandPath(s.Config.Config.Lint.Config)
	if filepath.IsAbs(p) {
		return p
	}
	dir := filepath.Dir(s.SpecPath)
	if s.SpecLoc.Root != "" {
		dir = s.SpecLoc.Root
	}
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, p)); err == nil {
			return filepath.Join(d, p)
		}
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil || filepath.Dir(d) == d {
			return ""
		}
	}
}

// LocalFiles lists the spec closure files that live on this machine's disk (not remote snapshots).
func (s *Session) LocalFiles() []*spec.File {
	var out []*spec.File
	for _, f := range s.Spec.Loaded {
		if f.Loc.Remote == nil {
			out = append(out, f)
		}
	}
	return out
}

// Lint checks the spec closure against the lint config; problems become issues per lint.enforce.
func (s *Session) Lint(ctx context.Context) spec.Issues {
	c := s.Config.Config.Lint
	if c.Enforce == "off" {
		return nil
	}
	level := spec.Warning
	if c.Enforce == "error" {
		level = spec.Error
	}
	cfgPath := s.LintConfigPath()
	var issues spec.Issues
	var lc *lint.Config
	if cfgPath != "" {
		var err error
		if lc, err = lint.LoadConfig(cfgPath); err != nil {
			return spec.Issues{{Level: spec.Warning, Msg: fmt.Sprintf("lint config %s: %v", cfgPath, err)}}
		}
	}
	var files []*spec.File
	for _, f := range s.LocalFiles() {
		// sops and msw fmt write SOPS files, and sops' "#ENC[...]" comments break the comments rule.
		if !f.Sops {
			files = append(files, f)
		}
	}
	report := func(f *spec.File, probs []lint.Problem) {
		for _, p := range probs {
			issues = append(issues, spec.Issue{Level: level, Pos: posOf(f, p), Msg: fmt.Sprintf("%s (%s)", p.Msg, p.Rule)})
		}
	}
	engine := c.Engine
	if engine == "builtin" && lc != nil {
		if un := lc.Unsupported(); len(un) > 0 {
			issues = append(issues, spec.Issue{Level: spec.Warning, Msg: fmt.Sprintf("the builtin lint engine does not check %s; set lint.engine: \"yamllint\"", strings.Join(un, ", "))})
		}
	}
	if engine == "yamllint" {
		bin, err := s.Config.Config.ResolveBinary("yamllint", os.Getenv)
		if err != nil {
			return append(issues, spec.Issue{Level: spec.Warning, Msg: "lint.engine is yamllint but " + err.Error()})
		}
		var paths []string
		for _, f := range files {
			paths = append(paths, f.Loc.Path)
		}
		res, err := lint.RunYamllint(ctx, bin.Path, cfgPath, paths)
		if err != nil {
			return append(issues, spec.Issue{Level: spec.Warning, Msg: "yamllint: " + err.Error()})
		}
		for _, f := range files {
			report(f, res[f.Loc.Path])
		}
		return issues
	}
	for _, f := range files {
		data, err := os.ReadFile(f.Loc.Path)
		if err != nil {
			continue
		}
		rel := f.Loc.Path
		if lc != nil {
			if r, err := filepath.Rel(filepath.Dir(cfgPath), f.Loc.Path); err == nil {
				rel = r
			}
		}
		report(f, lint.Check(lc, rel, data))
	}
	return issues
}

// FmtIssues warns about spec files that msw fmt would rewrite.
func (s *Session) FmtIssues() spec.Issues {
	var issues spec.Issues
	for _, f := range s.LocalFiles() {
		data, err := os.ReadFile(f.Loc.Path)
		if err != nil {
			continue
		}
		if need, err := yamlout.NeedsFormat(data, FmtOptionsFor(data, true)); err == nil && need {
			issues = append(issues, spec.Issue{Level: spec.Warning, Pos: posOf(f, lint.Problem{Line: 1, Col: 1}), Msg: "not in msw fmt style; run msw fmt"})
		}
	}
	return issues
}

// FmtOptionsFor keeps SOPS files to style-only changes so their MAC stays valid.
func FmtOptionsFor(data []byte, sort bool) yamlout.FmtOptions {
	t, err := ytree.Parse("", data)
	if err == nil && t.IsMap() && t.Get("sops") != nil {
		return yamlout.FmtOptions{StyleOnly: true}
	}
	return yamlout.FmtOptions{Sort: sort}
}

func posOf(f *spec.File, p lint.Problem) ytree.Pos {
	return ytree.Pos{File: f.Loc.Display, Line: p.Line, Col: p.Col}
}
