package source

import (
	"errors"
	"strings"
	"testing"
)

func TestParseRef(t *testing.T) {
	sha := strings.Repeat("a1", 20)
	cases := []struct {
		in                    string
		kind                  Kind
		key, ref, path, clone string
		err                   string
	}{
		{in: "debian.yaml", kind: KindLocal, path: "debian.yaml"},
		{in: "/abs/debian.yaml", kind: KindLocal, path: "/abs/debian.yaml"},
		{in: "~/ws/debian.yaml", kind: KindLocal, path: "~/ws/debian.yaml"},
		{in: "layers/*.yaml", kind: KindLocal, path: "layers/*.yaml"},
		{in: "https://github.com/me/ws/blob/main/debian.yaml", kind: KindGitHub, key: "github.com/me/ws", ref: "main", path: "debian.yaml"},
		{in: "https://github.com/me/ws/raw/v1.2/layers/x.yaml", kind: KindGitHub, key: "github.com/me/ws", ref: "v1.2", path: "layers/x.yaml"},
		{in: "https://www.github.com/me/ws/blob/feature/x/debian.yaml", kind: KindGitHub, key: "github.com/me/ws", ref: "feature", path: "x/debian.yaml"},
		{in: "https://github.com/me/ws/blob/" + sha + "/a/b.yaml", kind: KindGitHub, key: "github.com/me/ws", ref: sha, path: "a/b.yaml"},
		{in: "https://gitlab.com/grp/ws/-/blob/main/debian.yaml", kind: KindGitLab, key: "gitlab.com/grp/ws", ref: "main", path: "debian.yaml"},
		{in: "https://git.example.com/grp/sub/ws/-/blob/v2/layers/x.yaml", kind: KindGitLab, key: "git.example.com/grp/sub/ws", ref: "v2", path: "layers/x.yaml"},
		{in: "https://git.example.com:8443/grp/ws/-/raw/main/x.yaml", kind: KindGitLab, key: "git.example.com:8443/grp/ws", ref: "main", path: "x.yaml"},
		{in: "git::https://git.example.com/o/r.git//path/debian.yaml?ref=v1.2", kind: KindGit, key: "git.example.com/o/r", ref: "v1.2", path: "path/debian.yaml", clone: "https://git.example.com/o/r.git"},
		{in: "git::ssh://git@git.example.com/o/r.git//debian.yaml", kind: KindGit, key: "git.example.com/o/r", path: "debian.yaml", clone: "ssh://git@git.example.com/o/r.git"},
		{in: "git::git@github.com:me/ws.git//a/debian.yaml?ref=main", kind: KindGit, key: "github.com/me/ws", ref: "main", path: "a/debian.yaml", clone: "git@github.com:me/ws.git"},
		{in: "https://example.com/dir/debian.yaml", kind: KindHTTPS, key: "example.com", path: "dir/debian.yaml"},
		{in: "https://raw.githubusercontent.com/me/ws/main/debian.yaml", kind: KindHTTPS, key: "raw.githubusercontent.com", path: "me/ws/main/debian.yaml"},

		{in: "http://example.com/debian.yaml", err: "only HTTPS"},
		{in: "git::http://example.com/o/r.git//x.yaml", err: "only HTTPS"},
		{in: "git::file:///tmp/r.git//x.yaml", err: "only HTTPS"},
		{in: "ftp://example.com/x.yaml", err: "unsupported scheme"},
		{in: "git::ext::sh -c touch% /tmp/pwned//x.yaml", err: "expected git::https://"},
		{in: "https://github.com/me/ws", err: "expected https://github.com/<owner>/<repo>/blob/<ref>/<path>"},
		{in: "https://github.com/me/ws/tree/main/dir", err: "expected https://github.com"},
		{in: "https://github.com/me/ws/blob/main/../../x.yaml", err: "invalid path component"},
		{in: "https://example.com/a/../../x.yaml", err: "invalid path component"},
		{in: "https://example.com/dir/", err: "expected a URL of a file"},
		{in: "https://gitlab.com/ws/-/blob/main/x.yaml", err: "expected https://<host>/<group>/<project>"},
		{in: "git::https://example.com/o/r.git", err: "needs //<path>"},
		{in: "git::https://example.com/o/r.git//x.yaml?depth=1", err: "unsupported parameter"},
		{in: "", err: "empty reference"},
	}
	for _, c := range cases {
		r, err := ParseRef(c.in)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: want error %q, got %v (%+v)", c.in, c.err, err, r)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if r.Kind != c.kind || r.Key() != c.key || r.Ref != c.ref || r.Path != c.path || r.Clone != c.clone {
			t.Errorf("%q: got kind=%s key=%q ref=%q path=%q clone=%q", c.in, r.Kind, r.Key(), r.Ref, r.Path, r.Clone)
		}
		if r.IsRemote() != (c.kind != KindLocal) {
			t.Errorf("%q: IsRemote=%v", c.in, r.IsRemote())
		}
	}
	if _, err := ParseRef("http://example.com/x.yaml"); !errors.Is(err, ErrInsecure) {
		t.Errorf("want ErrInsecure, got %v", err)
	}
	if r, err := parseRef("http://127.0.0.1:8080/x.yaml", true); err != nil || r.Kind != KindHTTPS {
		t.Errorf("AllowHTTP: %+v %v", r, err)
	}
}

func TestSplitsAreShortestFirst(t *testing.T) {
	r, err := ParseRef("https://github.com/me/ws/blob/release/2026/q4/debian.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := []split{{"release", "2026/q4/debian.yaml"}, {"release/2026", "q4/debian.yaml"}, {"release/2026/q4", "debian.yaml"}}
	got := r.splits()
	if len(got) != len(want) {
		t.Fatalf("splits: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("split %d: got %v, want %v", i, got[i], want[i])
		}
	}
}

func TestRedact(t *testing.T) {
	cases := map[string]string{
		"https://user:s3cret@example.com/x.yaml":           "https://user@example.com/x.yaml",
		"git::https://oauth2:s3cret@gitlab.com/o/r.git//x": "git::https://oauth2@gitlab.com/o/r.git//x",
		"https://example.com/x.yaml?private_token=s3cret":  "https://example.com/x.yaml?private_token=xxxxx",
		"https://example.com/x.yaml?ref=main":              "https://example.com/x.yaml?ref=main",
		"git::git@github.com:me/ws.git//x.yaml":            "git::git@github.com:me/ws.git//x.yaml",
		"git::https://ghp_tok3n@github.com/o/r.git//x":     "git::https://xxxxx@github.com/o/r.git//x",
		"git::ssh://git@github.com/o/r.git//x":             "git::ssh://git@github.com/o/r.git//x",
	}
	for in, want := range cases {
		if got := redact(in); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAllowed(t *testing.T) {
	cases := []struct {
		patterns []string
		target   string
		want     bool
	}{
		{nil, "github.com/anyone/x", true},
		{[]string{"github.com/me/*"}, "github.com/me/ws", true},
		{[]string{"github.com/me/*"}, "github.com/other/ws", false},
		{[]string{"github.com/me/*"}, "github.com/meanie/ws", false},
		{[]string{"github.com/me"}, "github.com/me/ws", true},
		{[]string{"https://github.com/me/*"}, "github.com/me/ws", true},
		{[]string{"gitlab.com/grp/*"}, "gitlab.com/grp/sub/ws", true},
		{[]string{"example.com/specs/*"}, "example.com/specs/debian.yaml", true},
		{[]string{"example.com/specs/*"}, "example.com/other/debian.yaml", false},
		{[]string{"github.com/me/*", "example.com"}, "example.com/a/b.yaml", true},
	}
	for _, c := range cases {
		if got := allowed(c.patterns, c.target); got != c.want {
			t.Errorf("allowed(%v, %q) = %v", c.patterns, c.target, got)
		}
	}
}
