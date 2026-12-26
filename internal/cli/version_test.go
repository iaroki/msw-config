package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"msw/internal/app"
)

func TestVersionCommand(t *testing.T) {
	var out, errb bytes.Buffer
	if code := execute(context.Background(), app.System{}, []string{"version"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("version: %d %s", code, errb.String())
	}
	if got := out.String(); !strings.HasPrefix(got, "msw dev (commit none") {
		t.Fatalf("unexpected output: %q", got)
	}
}

func TestVersionRejectsArgs(t *testing.T) {
	var out, errb bytes.Buffer
	if code := execute(context.Background(), app.System{}, []string{"version", "extra"}, strings.NewReader(""), &out, &errb); code != 1 || !strings.Contains(errb.String(), "Error: unknown command") {
		t.Fatalf("version extra: %d %q", code, errb.String())
	}
}
