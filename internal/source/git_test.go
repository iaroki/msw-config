package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitRepo(t *testing.T, files map[string]string) (string, func(args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := filepath.Join(t.TempDir(), "o", "ws.git")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run("init", "-q", "-b", "main")
	commitFiles(t, dir, run, files)
	return dir, run
}

func commitFiles(t *testing.T, dir string, run func(...string) string, files map[string]string) string {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "c")
	return run("rev-parse", "HEAD")
}

func TestGitSource(t *testing.T) {
	repo, run := gitRepo(t, specFiles)
	first := run("rev-parse", "HEAD")
	run("tag", "-a", "-m", "v1", "v1")
	c := newClock()
	cache := t.TempDir()
	o := Options{CacheDir: cache, AllowHTTP: true, Now: c.now, Warn: func(string) {}, Getenv: func(string) string { return "" }}
	ref := "git::file://" + repo + "//debian.yaml?ref=main"

	loc := resolveOne(t, New(o), nil, ref)
	key := "file" + strings.TrimSuffix(repo, ".git")
	if loc.Remote.Commit != first || loc.Remote.Ref != "main" || loc.Remote.Key != key || loc.Remote.Rel != "debian.yaml" {
		t.Fatalf("remote: %+v", loc.Remote)
	}
	if _, err := os.Stat(filepath.Join(loc.Root, ".git")); err == nil {
		t.Fatal(".git kept in the snapshot")
	}
	if loc.Root != filepath.Join(cache, filepath.FromSlash(key), first) {
		t.Fatalf("root: %s", loc.Root)
	}
	r := New(o)
	root := resolveOne(t, r, nil, ref)
	if x := resolveOne(t, r, &root, "layers/x.yaml"); x.Remote.Commit != first {
		t.Fatalf("include: %+v", x.Remote)
	}

	second := commitFiles(t, repo, run, map[string]string{"layers/z.yaml": "---\nkind: \"layer\"\nversion: 1\n"})
	run("tag", "-a", "-m", "v2", "v2")
	if got := resolveOne(t, New(o), nil, ref).Remote.Commit; got != first {
		t.Fatalf("within TTL: %s", got)
	}
	v2 := resolveOne(t, New(o), nil, "git::file://"+repo+"//layers/z.yaml?ref=v2")
	if v2.Remote.Commit != second || v2.Remote.Ref != "v2" {
		t.Fatalf("annotated tag on a new commit: %+v", v2.Remote)
	}
	o.Refresh = true
	if got := resolveOne(t, New(o), nil, ref).Remote.Commit; got != second {
		t.Fatalf("refresh: %s", got)
	}
	o.Refresh = false

	tag := resolveOne(t, New(o), nil, "git::file://"+repo+"//debian.yaml?ref=v1")
	if tag.Remote.Commit != first || tag.Remote.Ref != "v1" {
		t.Fatalf("annotated tag: %+v", tag.Remote)
	}
	head := resolveOne(t, New(o), nil, "git::file://"+repo+"//debian.yaml")
	if head.Remote.Commit != second || head.Remote.Ref != "" {
		t.Fatalf("default branch: %+v", head.Remote)
	}

	if err := os.RemoveAll(filepath.Join(cache, filepath.FromSlash(key), first)); err != nil {
		t.Fatal(err)
	}
	o.Pins = map[string]string{key: first}
	o.Refresh = true
	if got := resolveOne(t, New(o), nil, ref).Remote.Commit; got != first {
		t.Fatalf("pinned: %s", got)
	}
	o.Pins = nil
	o.Refresh = false

	if got := resolveOne(t, New(o), nil, "git::file://"+repo+"//debian.yaml?ref="+second).Remote.Commit; got != second {
		t.Fatalf("sha ref: %s", got)
	}

	if err := os.Rename(repo, repo+".moved"); err != nil {
		t.Fatal(err)
	}
	c.add(time.Hour)
	o.Offline = true
	if got := resolveOne(t, New(o), nil, ref).Remote.Commit; got != second {
		t.Fatalf("offline: %s", got)
	}
	o.Offline = false
	if _, err := New(o).Resolve(context.Background(), nil, ref); err == nil || !strings.Contains(err.Error(), "git ls-remote") {
		t.Fatalf("missing repository: %v", err)
	}
}

func TestGitSourceRejectsEscapingSymlink(t *testing.T) {
	repo, run := gitRepo(t, specFiles)
	if err := os.Symlink("../../../../etc/passwd", filepath.Join(repo, "passwd")); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, repo, run, nil)
	cache := t.TempDir()
	o := Options{CacheDir: cache, AllowHTTP: true, Warn: func(string) {}, Getenv: func(string) string { return "" }}
	_, err := New(o).Resolve(context.Background(), nil, "git::file://"+repo+"//debian.yaml?ref=main")
	if err == nil || !strings.Contains(err.Error(), "points outside the snapshot") {
		t.Fatalf("want symlink rejection, got %v", err)
	}
	entries, _ := ListCache(cache)
	if len(entries) != 0 {
		t.Fatalf("rejected snapshot kept: %+v", entries)
	}
}

func TestGitCredentialsRedacted(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	const secret = "s3cretPassw0rd"
	o := Options{CacheDir: t.TempDir(), AllowHTTP: true, Warn: func(string) {}, Getenv: func(string) string { return "" }}
	for _, userinfo := range []string{"user:" + secret, secret} {
		_, err := New(o).Resolve(context.Background(), nil, "git::http://"+userinfo+"@127.0.0.1:1/o/r.git//x.yaml?ref=main")
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("want a redacted error, got %v", err)
		}
	}
}

func TestGitIgnoresCallerRepository(t *testing.T) {
	repo, run := gitRepo(t, specFiles)
	head := run("rev-parse", "HEAD")
	other, otherRun := gitRepo(t, map[string]string{"keep.txt": "mine\n"})
	before := otherRun("rev-parse", "HEAD")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))
	o := Options{CacheDir: t.TempDir(), AllowHTTP: true, Warn: func(string) {}, Getenv: func(string) string { return "" }}
	for _, ref := range []string{"git::file://" + repo + "//debian.yaml?ref=main", "git::file://" + repo + "//debian.yaml?ref=" + head} {
		if _, err := New(o).Resolve(context.Background(), nil, ref); err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	os.Unsetenv("GIT_DIR")
	os.Unsetenv("GIT_WORK_TREE")
	os.Unsetenv("GIT_INDEX_FILE")
	if after := otherRun("rev-parse", "HEAD"); after != before {
		t.Fatalf("caller repository moved from %s to %s", before, after)
	}
	if st := otherRun("status", "--porcelain"); st != "" {
		t.Fatalf("caller repository changed:\n%s", st)
	}
	if _, err := os.Stat(filepath.Join(other, "debian.yaml")); err == nil {
		t.Fatal("snapshot checked out into the caller's work tree")
	}
}
