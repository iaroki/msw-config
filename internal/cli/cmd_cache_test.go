package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCacheListAndClean(t *testing.T) {
	e := newEnv(t)
	cache := filepath.Join(e.dir, "cache", "msw", "sources")
	out, code := e.run("cache", "list")
	if code != 0 || !strings.Contains(out, "No cached snapshots in "+cache) {
		t.Fatalf("empty list: %d\n%s", code, out)
	}
	oldSHA, newSHA := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, sha := range []string{oldSHA, newSHA} {
		writeTestFile(t, filepath.Join(cache, "github.com", "me", "ws", sha, "debian.yaml"), "---\nkind: \"spec\"\nversion: 1\n")
	}
	old := time.Now().Add(-60 * 24 * time.Hour) // 60d
	if err := os.Chtimes(filepath.Join(cache, "github.com", "me", "ws", oldSHA), old, old); err != nil {
		t.Fatal(err)
	}
	out, code = e.run("cache", "list")
	if code != 0 || !strings.Contains(out, "github.com/me/ws  aaaaaaaaaaaa") || !strings.Contains(out, "bbbbbbbbbbbb") || !strings.Contains(out, "60d ago") || !strings.Contains(out, "2 snapshot(s)") {
		t.Fatalf("list: %d\n%s", code, out)
	}
	out, code = e.run("cache", "clean")
	if code != 0 || !strings.Contains(out, "removed github.com/me/ws@aaaaaaaaaaaa") || !strings.Contains(out, "Removed 1 snapshot(s)") {
		t.Fatalf("clean: %d\n%s", code, out)
	}
	out, _ = e.run("cache", "list")
	if strings.Contains(out, "aaaaaaaaaaaa") || !strings.Contains(out, "bbbbbbbbbbbb") {
		t.Fatalf("after clean:\n%s", out)
	}
	if out, code = e.run("cache", "clean", "--older-than", "0"); code != 0 || !strings.Contains(out, "Removed 1 snapshot(s)") {
		t.Fatalf("clean all: %d\n%s", code, out)
	}
	if out, _ = e.run("cache", "list"); !strings.Contains(out, "No cached snapshots") {
		t.Fatalf("after clean all:\n%s", out)
	}
}
