package downloads

import (
	"strings"
	"testing"
)

func names(ns ...string) *release {
	r := &release{Tag: "v1"}
	for _, n := range ns {
		r.Assets = append(r.Assets, asset{Name: n})
	}
	return r
}

func TestPickAsset(t *testing.T) {
	cases := []struct {
		rel        *release
		glob, want string
		goos, arch string
		err        string
	}{
		{rel: names("lazygit_0.44.1_Linux_x86_64.tar.gz", "lazygit_0.44.1_Darwin_arm64.tar.gz", "checksums.txt"), goos: "linux", arch: "amd64", want: "lazygit_0.44.1_Linux_x86_64.tar.gz"},
		{rel: names("rg-14-aarch64-apple-darwin.tar.gz", "rg-14-x86_64-unknown-linux-musl.tar.gz", "rg-14-x86_64-unknown-linux-musl.tar.gz.sha256"), goos: "darwin", arch: "arm64", want: "rg-14-aarch64-apple-darwin.tar.gz"},
		{rel: names("fd-linux-amd64.zip", "fd-linux-amd64.tar.gz", "fd_linux_amd64.deb"), goos: "linux", arch: "amd64", want: "fd-linux-amd64.tar.gz"},
		{rel: names("tool-linux-amd64", "tool-linux-amd64.sig"), goos: "linux", arch: "amd64", want: "tool-linux-amd64"},
		{rel: names("a-linux-amd64.tar.gz", "b-linux-x86_64.tar.gz"), goos: "linux", arch: "amd64", err: "several assets"},
		{rel: names("a-windows-amd64.zip"), goos: "linux", arch: "amd64", err: "no asset for linux/amd64"},
		{rel: names("x.tar.gz", "y.tar.gz"), glob: "y.*", goos: "linux", arch: "amd64", want: "y.tar.gz"},
		{rel: names("x.tar.gz"), glob: "z*", goos: "linux", arch: "amd64", err: "no asset matching"},
	}
	for _, c := range cases {
		a, err := pickAsset(c.rel, c.glob, c.goos, c.arch)
		switch {
		case c.err != "":
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%v: err %v, want %q", c.rel.Assets, err, c.err)
			}
		case err != nil:
			t.Errorf("%v: %v", c.rel.Assets, err)
		case a.Name != c.want:
			t.Errorf("%v: picked %s, want %s", c.rel.Assets, a.Name, c.want)
		}
	}
}

func TestFindSum(t *testing.T) {
	h := strings.Repeat("ab", 32)
	if got := findSum([]byte(h+"  ./dist/tool.tar.gz\n"+strings.Repeat("cd", 32)+" *other\n"), "tool.tar.gz", false); got != h {
		t.Errorf("list: %q", got)
	}
	if got := findSum([]byte(strings.ToUpper(h)+"\n"), "tool", true); got != h {
		t.Errorf("own file: %q", got)
	}
	if got := findSum([]byte(h+"  tool2\n"), "tool", false); got != "" {
		t.Errorf("wrong name matched: %q", got)
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"v1.2.0", "1.10.0", -1}, {"v2", "v1.9.9", 1}, {"1.0", "v1.0.0", 0}, {"nightly", "nightly", 0}} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("%s vs %s: %d", c.a, c.b, got)
		}
	}
}
