// Package ui renders plans, progress and prompts.
package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"msw/internal/engine"
	"msw/internal/resource"
)

type Style struct {
	Color         bool
	ShowUnchanged bool
	ShowSensitive bool
	// ModuleLabel adds backend names to module headers, e.g. "packages.system (apt)".
	ModuleLabel func(module string) string
}

const (
	cReset  = "\033[0m"
	cGreen  = "\033[32m"
	cRed    = "\033[31m"
	cYellow = "\033[33m"
	cCyan   = "\033[36m"
	cBold   = "\033[1m"
	cDim    = "\033[2m"
)

func (s Style) paint(code, text string) string {
	if !s.Color {
		return text
	}
	return code + text + cReset
}

// Symbol is the one-character marker for an action.
func Symbol(c *resource.Change) string {
	switch {
	case c.Blocked != "":
		return "x"
	case c.Drift && (c.Action == resource.Recreate || c.Action == resource.Update):
		return "!"
	}
	switch c.Action {
	case resource.Create, resource.Recreate:
		return "+"
	case resource.Update:
		return "~"
	case resource.Delete, resource.Remove, resource.Forget:
		return "-"
	case resource.Adopt:
		return "="
	}
	return " "
}

func (s Style) color(c *resource.Change) string {
	switch Symbol(c) {
	case "+":
		return cGreen
	case "-", "x":
		return cRed
	case "~", "!":
		return cYellow
	case "=":
		return cCyan
	}
	return cDim
}

// Detail renders the detail column, hiding sensitive values.
func (s Style) Detail(c *resource.Change) string {
	parts := []string{}
	if c.Detail != "" {
		parts = append(parts, c.Detail)
	}
	if c.Detail == "" && len(c.Diff) > 0 {
		for _, d := range c.Diff {
			if (d.Sensitive || c.Sensitive) && !s.ShowSensitive {
				parts = append(parts, d.Name+" (sensitive)")
				continue
			}
			parts = append(parts, fmt.Sprintf("%s -> %s", d.Old, d.New))
		}
	}
	if c.Dependency {
		parts = append(parts, "(dependency of selection)")
	}
	return strings.Join(parts, " ")
}

// RenderPlan writes the human-readable plan.
func RenderPlan(w io.Writer, p *engine.Plan, st Style) {
	renderChanges(w, p, st)
	fmt.Fprintln(w, Summary(p))
}

// RenderPartial shows what was planned before planning failed, without a summary that would read as success.
func RenderPartial(w io.Writer, p *engine.Plan, st Style) {
	renderChanges(w, p, st)
	fmt.Fprintln(w, st.paint(cRed, "Planning failed; the changes above are incomplete."))
}

func renderChanges(w io.Writer, p *engine.Plan, st Style) {
	for _, h := range p.Header {
		fmt.Fprintln(w, st.paint(cDim, h))
	}
	for _, sk := range p.Skips {
		fmt.Fprintln(w, st.paint(cDim, fmt.Sprintf("skip: %s (%s)", sk.Selector, sk.Origin)))
	}
	for _, sm := range p.SkippedModules {
		fmt.Fprintln(w, st.paint(cDim, fmt.Sprintf("skipped: %s: %s", sm.Module, sm.Reason)))
	}
	if len(p.Header)+len(p.Skips)+len(p.SkippedModules) > 0 {
		fmt.Fprintln(w)
	}
	shown := []*resource.Change{}
	for _, c := range p.Changes {
		if c.Action != resource.Noop || st.ShowUnchanged {
			shown = append(shown, c)
		}
	}
	width := 28
	for _, c := range shown {
		if l := len(c.Addr.ID) + 2; l > width && l < 60 {
			width = l
		}
	}
	mod := ""
	for _, c := range shown {
		if c.Addr.Module != mod {
			mod = c.Addr.Module
			label := mod
			if st.ModuleLabel != nil {
				label = st.ModuleLabel(mod)
			}
			fmt.Fprintln(w, st.paint(cBold, label))
		}
		sym := Symbol(c)
		verb := c.Label
		if verb == "" {
			verb = string(c.Action)
		}
		if c.Action == resource.Noop {
			verb = "ok"
		}
		id := c.Addr.ID
		line := fmt.Sprintf("  %s %-*s %-12s %s", sym, width, id, verb, st.Detail(c))
		fmt.Fprintln(w, st.paint(st.color(c), strings.TrimRight(line, " ")))
		for _, n := range c.Notes {
			fmt.Fprintln(w, "        "+n)
		}
		if c.Reason != "" && c.Detail == "" && c.Action != resource.Noop {
			fmt.Fprintln(w, st.paint(cDim, "        "+c.Reason))
		}
		if len(c.Deferred) > 0 {
			fmt.Fprintln(w, st.paint(cDim, "        checked again before apply: "+strings.Join(c.Deferred, ", ")))
		}
		if c.Blocked != "" {
			fmt.Fprintln(w, st.paint(cRed, "        blocked: "+c.Blocked))
		}
		if c.Preview != "" {
			for l := range strings.SplitSeq(c.Preview, "\n") {
				fmt.Fprintln(w, st.previewLine(l))
			}
		}
	}
	if len(shown) > 0 {
		fmt.Fprintln(w)
	}
	for _, warn := range p.Warnings {
		fmt.Fprintln(w, st.paint(cYellow, "warning: "+warn))
	}
}

// previewLine indents a preview line and colors unified diff markers.
func (s Style) previewLine(l string) string {
	out := "        " + l
	switch {
	case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
		return s.paint(cBold, out)
	case strings.HasPrefix(l, "@@"):
		return s.paint(cCyan, out)
	case strings.HasPrefix(l, "+"):
		return s.paint(cGreen, out)
	case strings.HasPrefix(l, "-"):
		return s.paint(cRed, out)
	}
	return out
}

// Summary is the closing "Plan: ..." line.
func Summary(p *engine.Plan) string {
	var create, change, remove, adopt, drift, blocked int
	for _, c := range p.Pending() {
		if c.Blocked != "" {
			blocked++
		}
		switch {
		case c.Drift:
			drift++
		case c.Action == resource.Create:
			create++
		case c.Action == resource.Update, c.Action == resource.Recreate:
			change++
		case c.Action.IsRemoval(), c.Action == resource.Forget:
			remove++
		case c.Action == resource.Adopt:
			adopt++
		}
	}
	kept := 0
	for _, c := range p.Changes {
		if c.Conflict && c.Action == resource.Noop {
			kept++
		}
	}
	if create+change+remove+adopt+drift == 0 {
		if kept > 0 {
			return fmt.Sprintf("No changes. %d file(s) keep local edits that differ from their source.", kept)
		}
		return "No changes. The system matches the spec."
	}
	parts := []string{
		fmt.Sprintf("%d to create", create),
		fmt.Sprintf("%d to change", change),
		fmt.Sprintf("%d to remove", remove),
		fmt.Sprintf("%d to adopt", adopt),
	}
	if drift > 0 {
		s := "repair"
		if drift > 1 {
			s = "repairs"
		}
		parts = append(parts, fmt.Sprintf("%d drift %s", drift, s))
	}
	out := "Plan: " + strings.Join(parts, ", ") + "."
	if blocked > 0 {
		out += fmt.Sprintf(" %d blocked.", blocked)
	}
	return out
}

type jsonChange struct {
	Address    string   `json:"address"`
	Action     string   `json:"action"`
	Label      string   `json:"label,omitempty"`
	Detail     string   `json:"detail,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Notes      []string `json:"notes,omitempty"`
	Blocked    string   `json:"blocked,omitempty"`
	Dependency bool     `json:"dependency,omitempty"`
	Drift      bool     `json:"drift,omitempty"`
	Sensitive  bool     `json:"sensitive,omitempty"`
	Deferred   []string `json:"deferred,omitempty"`
}

type jsonPlan struct {
	Header         []string               `json:"header,omitempty"`
	Skips          []engine.Skip          `json:"skips,omitempty"`
	SkippedModules []engine.SkippedModule `json:"skipped_modules,omitempty"`
	Changes        []jsonChange           `json:"changes"`
	Waves          [][]string             `json:"waves"`
	Summary        string                 `json:"summary"`
	Warnings       []string               `json:"warnings,omitempty"`
}

// RenderJSON writes the plan as JSON; sensitive details are never included.
func RenderJSON(w io.Writer, p *engine.Plan, st Style) error {
	st.ShowSensitive = false
	jp := jsonPlan{Header: p.Header, Skips: p.Skips, SkippedModules: p.SkippedModules, Summary: Summary(p), Warnings: p.Warnings, Changes: []jsonChange{}}
	for _, c := range p.Changes {
		if c.Action == resource.Noop && !st.ShowUnchanged {
			continue
		}
		jp.Changes = append(jp.Changes, jsonChange{Address: c.Addr.String(), Action: string(c.Action), Label: c.Label, Detail: st.Detail(c), Reason: c.Reason,
			Notes: c.Notes, Blocked: c.Blocked, Dependency: c.Dependency, Drift: c.Drift, Sensitive: c.Sensitive, Deferred: c.Deferred})
	}
	for _, wv := range p.Waves {
		var ws []string
		for _, a := range wv {
			ws = append(ws, a.String())
		}
		sort.Strings(ws)
		jp.Waves = append(jp.Waves, ws)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(jp)
}
