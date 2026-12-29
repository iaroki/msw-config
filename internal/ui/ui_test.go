package ui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"

	"msw/internal/engine"
	"msw/internal/resource"
)

func prompter(in string) (*Prompter, *bytes.Buffer) {
	var out bytes.Buffer
	return &Prompter{In: strings.NewReader(in), Out: &out}, &out
}

func TestConfirm(t *testing.T) {
	for _, c := range []struct {
		in        string
		def, want bool
	}{
		{"y\n", false, true},
		{"YES\n", false, true},
		{"n\n", true, false},
		{"\n", true, true},
		{"", false, false},
		{"maybe\n", true, false},
	} {
		p, out := prompter(c.in)
		got, err := p.Confirm("Continue?", c.def)
		if err != nil || got != c.want {
			t.Errorf("Confirm(%q, %v) = %v, %v", c.in, c.def, got, err)
		}
		if hint := map[bool]string{true: "[Y/n]", false: "[y/N]"}[c.def]; !strings.Contains(out.String(), "Continue? "+hint) {
			t.Errorf("prompt %q", out.String())
		}
	}
}

func TestPrompterReadsSequentialAnswers(t *testing.T) {
	p, out := prompter("s\n1,3\n")
	ans, err := p.Approve(3)
	if err != nil || ans != ApproveSelect || !strings.Contains(out.String(), "Apply 3 changes? [y/N/s]") {
		t.Fatalf("Approve = %v, %v; %q", ans, err, out.String())
	}
	idx, err := p.Select([]string{"a", "b", "c"})
	if err != nil || !slices.Equal(idx, []int{0, 2}) || !strings.Contains(out.String(), "   3) c") {
		t.Fatalf("Select = %v, %v; %q", idx, err, out.String())
	}
}

func TestApproveSingular(t *testing.T) {
	p, out := prompter("y\n")
	if ans, err := p.Approve(1); err != nil || ans != ApproveYes || !strings.Contains(out.String(), "Apply 1 change? ") {
		t.Fatalf("Approve = %v, %v; %q", ans, err, out.String())
	}
	p, _ = prompter("")
	if ans, _ := p.Approve(2); ans != ApproveNo {
		t.Fatalf("EOF approved: %v", ans)
	}
}

func TestInputCancelled(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	p := &Prompter{Ctx: ctx, In: r, Out: &out}
	done := make(chan error, 1)
	go func() {
		_, err := p.Input("name: ")
		done <- err
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Input after cancel: %v", err)
	}
	if _, err := p.Confirm("again?", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("Confirm after cancel: %v", err)
	}
}

func TestChooseRetries(t *testing.T) {
	p, out := prompter("x\nk\n")
	got, err := p.Choose("Conflict", []string{"overwrite", "keep"}, "overwrite")
	if err != nil || got != "keep" || !strings.Contains(out.String(), "choose one of: overwrite, keep") {
		t.Fatalf("Choose = %q, %v; %q", got, err, out.String())
	}
}

func TestParseRanges(t *testing.T) {
	got, err := ParseRanges(" 2, 4-5 ,2,", 5)
	if err != nil || !slices.Equal(got, []int{1, 3, 4}) {
		t.Fatalf("ParseRanges = %v, %v", got, err)
	}
	if got, err := ParseRanges("", 3); err != nil || len(got) != 0 {
		t.Fatalf("empty = %v, %v", got, err)
	}
	for _, bad := range []string{"0", "6", "3-2", "1x", "a-b", "1-"} {
		if _, err := ParseRanges(bad, 5); err == nil {
			t.Errorf("ParseRanges(%q) accepted", bad)
		}
	}
}

func change(action resource.Action, id string) *resource.Change {
	return &resource.Change{Addr: resource.Addr("packages.system", id), Action: action, Label: string(action)}
}

func TestProgress(t *testing.T) {
	var buf bytes.Buffer
	p := &Progress{W: &buf, Quiet: true}
	ok, failed := change(resource.Create, "htop"), change(resource.Create, "vim")
	p.Start(ok)
	p.Done(ok, resource.Result{})
	p.Done(failed, resource.Result{Err: errors.New("boom")})
	p.Done(change(resource.Create, "jq"), resource.Result{Skipped: "dependency failed"})
	got := buf.String()
	if strings.Contains(got, "htop") || !strings.Contains(got, "x packages.system:vim create failed: boom") || !strings.Contains(got, "- packages.system:jq skipped: dependency failed") {
		t.Fatalf("quiet progress:\n%s", got)
	}
	buf.Reset()
	p = &Progress{W: &buf, Timestamps: true}
	p.Done(ok, resource.Result{})
	if !regexp.MustCompile(`^\d\d:\d\d:\d\d   \+ packages.system:htop create`).MatchString(buf.String()) {
		t.Fatalf("timestamped progress: %q", buf.String())
	}
}

func sensitivePlan() *engine.Plan {
	c := change(resource.Update, "token")
	c.Diff = []resource.AttrDiff{{Name: "content", Old: "old-secret", New: "new-secret", Sensitive: true}}
	return &engine.Plan{Changes: []*resource.Change{c}, ByAddr: map[resource.Address]*resource.Change{c.Addr: c}}
}

func TestRenderHidesSensitive(t *testing.T) {
	var buf bytes.Buffer
	RenderPlan(&buf, sensitivePlan(), Style{})
	if got := buf.String(); strings.Contains(got, "secret") || !strings.Contains(got, "content (sensitive)") || !strings.Contains(got, "Plan: 0 to create, 1 to change") {
		t.Fatalf("text:\n%s", got)
	}
	buf.Reset()
	RenderPlan(&buf, sensitivePlan(), Style{ShowSensitive: true})
	if !strings.Contains(buf.String(), "old-secret -> new-secret") {
		t.Fatalf("--show-sensitive:\n%s", buf.String())
	}
	buf.Reset()
	if err := RenderJSON(&buf, sensitivePlan(), Style{ShowSensitive: true}); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); strings.Contains(got, "secret\"") || strings.Contains(got, "new-secret") || !strings.Contains(got, `"detail": "content (sensitive)"`) {
		t.Fatalf("json:\n%s", got)
	}
}

func TestRenderPreview(t *testing.T) {
	c := change(resource.Update, "x")
	c.Preview = "--- a\n+++ b\n@@ -1 +1 @@\n-old\n+new"
	var buf bytes.Buffer
	RenderPlan(&buf, &engine.Plan{Changes: []*resource.Change{c}}, Style{})
	if !strings.Contains(buf.String(), "\n        --- a\n        +++ b\n        @@ -1 +1 @@\n        -old\n        +new\n") {
		t.Fatalf("preview:\n%s", buf.String())
	}
	buf.Reset()
	RenderPlan(&buf, &engine.Plan{Changes: []*resource.Change{c}}, Style{Color: true})
	if !strings.Contains(buf.String(), cGreen+"        +new"+cReset) || !strings.Contains(buf.String(), cRed+"        -old"+cReset) {
		t.Fatalf("colored preview:\n%q", buf.String())
	}
}

func TestSummary(t *testing.T) {
	if got := Summary(&engine.Plan{Changes: []*resource.Change{change(resource.Noop, "htop")}}); got != "No changes. The system matches the spec." {
		t.Fatalf("no-op summary: %q", got)
	}
	kept := change(resource.Noop, "~/.zshrc")
	kept.Conflict = true
	if got := Summary(&engine.Plan{Changes: []*resource.Change{kept}}); got != "No changes. 1 file(s) keep local edits that differ from their source." {
		t.Fatalf("kept summary: %q", got)
	}
	blocked := change(resource.Remove, "sudo")
	blocked.Blocked = "privilege tool"
	drift := change(resource.Update, "vim")
	drift.Drift = true
	p := &engine.Plan{Changes: []*resource.Change{change(resource.Create, "jq"), blocked, drift, change(resource.Adopt, "git")}}
	if got := Summary(p); got != "Plan: 1 to create, 0 to change, 1 to remove, 1 to adopt, 1 drift repair. 1 blocked." {
		t.Fatalf("summary: %q", got)
	}
}
