package source

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// gitRepoEnv is "git rev-parse --local-env-vars" minus the -c overrides; inherited, they point git at the caller's repository.
var gitRepoEnv = []string{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG", "GIT_OBJECT_DIRECTORY", "GIT_DIR", "GIT_WORK_TREE",
	"GIT_IMPLICIT_WORK_TREE", "GIT_GRAFT_FILE", "GIT_INDEX_FILE", "GIT_NO_REPLACE_OBJECTS",
	"GIT_REPLACE_REF_BASE", "GIT_PREFIX", "GIT_SHALLOW_FILE", "GIT_COMMON_DIR",
}

type gitBackend struct {
	r   *Resolver
	url string
}

func (g *gitBackend) run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, g.r.opts.GitBin, args...)
	cmd.Dir = dir
	protocols := "https:ssh"
	if g.r.opts.AllowHTTP {
		protocols += ":http:file"
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(gitRepoEnv, k)
	})
	cmd.Env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL="+protocols)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if lines := strings.Split(msg, "\n"); len(lines) > 3 {
			msg = strings.Join(lines[len(lines)-3:], "\n")
		}
		if msg != "" {
			return "", fmt.Errorf("git %s: %v: %s", args[0], err, msg)
		}
		return "", fmt.Errorf("git %s: %v", args[0], err)
	}
	return stdout.String(), nil
}

func (g *gitBackend) resolve(ctx context.Context, ref string) (string, error) {
	args := []string{"ls-remote", "--", g.url, refName(ref)}
	if ref != "" {
		args = append(args, ref+"^{}")
	}
	out, err := g.run(ctx, "", args...)
	if err != nil {
		return "", err
	}
	found := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		if sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && isSHA(sha) {
			found[name] = sha
		}
	}
	want := []string{"HEAD"}
	if ref != "" {
		want = []string{"refs/heads/" + ref, "refs/tags/" + ref + "^{}", "refs/tags/" + ref, ref}
	}
	for _, w := range want {
		if sha, ok := found[w]; ok {
			return sha, nil
		}
	}
	return "", errRefNotFound
}

func (g *gitBackend) hint() string {
	return "git:: sources use your git credential helpers and SSH agent"
}

func (g *gitBackend) fetch(ctx context.Context, ref, commit, dir string, exact bool) (string, error) {
	if exact || isSHA(ref) {
		if _, err := g.run(ctx, "", "init", "-q", dir); err != nil {
			return "", err
		}
		if _, err := g.run(ctx, dir, "fetch", "-q", "--depth", "1", "--no-tags", "--", g.url, commit); err != nil {
			return "", err
		}
		if _, err := g.run(ctx, dir, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
			return "", err
		}
	} else {
		args := []string{"clone", "-q", "--depth", "1", "--no-tags"}
		if ref != "" {
			args = append(args, "--branch", ref)
		}
		if _, err := g.run(ctx, "", append(args, "--", g.url, dir)...); err != nil {
			return "", err
		}
	}
	out, err := g.run(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		return "", err
	}
	if err := checkTree(dir, limits{maxBytes: g.r.opts.MaxArchiveBytes, maxFiles: g.r.opts.MaxFiles}); err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}
