package ui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"msw/internal/resource"
)

// Progress prints one line per finished change.
type Progress struct {
	W     io.Writer
	Style Style
	// Quiet hides successful changes; failures and skips are always shown.
	Quiet      bool
	Timestamps bool
	mu         sync.Mutex
	starts     map[resource.Address]time.Time
}

func (p *Progress) Start(c *resource.Change) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.starts == nil {
		p.starts = map[resource.Address]time.Time{}
	}
	p.starts[c.Addr] = time.Now()
}

func (p *Progress) Done(c *resource.Change, r resource.Result) {
	p.mu.Lock()
	defer p.mu.Unlock()
	verb := c.Label
	if verb == "" {
		verb = string(c.Action)
	}
	switch {
	case r.Err != nil:
		p.println(cRed, fmt.Sprintf("  x %s %s failed: %v", c.Addr, verb, r.Err))
	case r.Skipped != "":
		p.println(cYellow, fmt.Sprintf("  - %s skipped: %s", c.Addr, r.Skipped))
	case !p.Quiet:
		d := time.Since(p.starts[c.Addr]).Round(10 * time.Millisecond)
		p.println(p.Style.color(c), fmt.Sprintf("  %s %s %s (%s)", Symbol(c), c.Addr, verb, d))
	}
	for _, n := range r.Notes {
		p.println("", "      "+n)
	}
}

func (p *Progress) println(color, text string) {
	if color != "" {
		text = p.Style.paint(color, text)
	}
	if p.Timestamps {
		text = time.Now().Format("15:04:05 ") + text
	}
	fmt.Fprintln(p.W, text)
}

// IsTerminal reports whether v is an *os.File attached to a terminal.
func IsTerminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// Prompter asks questions on a terminal. Ctx cancellation (Ctrl-C) aborts a pending question.
type Prompter struct {
	Ctx context.Context
	In  io.Reader
	Out io.Writer
	// Hold, when set, hides the progress line while a question waits.
	Hold func() (release func())
	r    *bufio.Reader
}

// Input asks for one line; end of input counts as an empty answer.
func (p *Prompter) Input(prompt string) (string, error) {
	ctx := p.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if p.r == nil {
		p.r = bufio.NewReader(p.In)
	}
	if p.Hold != nil {
		defer p.Hold()()
	}
	fmt.Fprint(p.Out, prompt)
	type answer struct {
		s   string
		err error
	}
	ch := make(chan answer, 1)
	go func() {
		s, err := p.r.ReadString('\n')
		ch <- answer{s, err}
	}()
	select {
	case <-ctx.Done():
		fmt.Fprintln(p.Out)
		return "", ctx.Err()
	case a := <-ch:
		if a.err != nil && !errors.Is(a.err, io.EOF) {
			return "", a.err
		}
		return strings.TrimSpace(a.s), nil
	}
}

func (p *Prompter) Confirm(msg string, def bool) (bool, error) {
	hint := "[y/N]"
	if def {
		hint = "[Y/n]"
	}
	s, err := p.Input(msg + " " + hint + " ")
	if err != nil {
		return false, err
	}
	switch strings.ToLower(s) {
	case "":
		return def, nil
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

func (p *Prompter) Choose(msg string, options []string, def string) (string, error) {
	for {
		s, err := p.Input(fmt.Sprintf("%s [%s] (default %s): ", msg, strings.Join(options, "/"), def))
		if err != nil {
			return "", err
		}
		if s == "" {
			return def, nil
		}
		for _, o := range options {
			if strings.EqualFold(o, s) || strings.EqualFold(o[:1], s) {
				return o, nil
			}
		}
		fmt.Fprintf(p.Out, "choose one of: %s\n", strings.Join(options, ", "))
	}
}

// ApproveAnswer is the reply to "Apply N changes? [y/N/s]".
type ApproveAnswer int

const (
	ApproveNo ApproveAnswer = iota
	ApproveYes
	ApproveSelect
)

func (p *Prompter) Approve(n int) (ApproveAnswer, error) {
	noun := "changes"
	if n == 1 {
		noun = "change"
	}
	s, err := p.Input(fmt.Sprintf("Apply %d %s? [y/N/s] ", n, noun))
	if err != nil {
		return ApproveNo, err
	}
	switch strings.ToLower(s) {
	case "y", "yes":
		return ApproveYes, nil
	case "s", "select":
		return ApproveSelect, nil
	}
	return ApproveNo, nil
}

// Select lets the user pick changes by number; returns the chosen indexes.
func (p *Prompter) Select(items []string) ([]int, error) {
	for i, it := range items {
		fmt.Fprintf(p.Out, "  %2d) %s\n", i+1, it)
	}
	s, err := p.Input("Changes to apply (e.g. 1,3-5; empty for none): ")
	if err != nil {
		return nil, err
	}
	return ParseRanges(s, len(items))
}

// ParseRanges parses "1,3-5" into zero-based indexes.
func ParseRanges(s string, n int) ([]int, error) {
	var out []int
	seen := map[int]bool{}
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lo, hi := part, part
		if a, b, ok := strings.Cut(part, "-"); ok {
			lo, hi = a, b
		}
		l, err1 := strconv.Atoi(strings.TrimSpace(lo))
		h, err2 := strconv.Atoi(strings.TrimSpace(hi))
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("bad selection %q", part)
		}
		if l < 1 || h > n || l > h {
			return nil, fmt.Errorf("selection %q out of range 1-%d", part, n)
		}
		for i := l; i <= h; i++ {
			if !seen[i-1] {
				seen[i-1] = true
				out = append(out, i-1)
			}
		}
	}
	return out, nil
}
