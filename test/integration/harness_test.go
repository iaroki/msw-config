//go:build integration

// Package integration runs msw against real distributions in podman containers.
package integration

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var (
	distro = envOr("MSW_ITEST_DISTRO", "debian")
	root   string
	binary string
	image  string
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func TestMain(m *testing.M) {
	if _, err := exec.LookPath("podman"); err != nil {
		fmt.Println("podman not found; skipping integration tests")
		os.Exit(0)
	}
	wd, _ := os.Getwd()
	root = filepath.Clean(filepath.Join(wd, "..", ".."))
	tmp, err := os.MkdirTemp("", "msw-itest-")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(tmp, "msw")
	build := exec.Command("go", "build", "-trimpath", "-o", binary, "./cmd/msw")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Printf("build msw: %v\n%s", err, out)
		os.Exit(1)
	}
	image = "localhost/msw-itest-" + distro
	if out, err := exec.Command("podman", "build", "-q", "-t", image, "-f", filepath.Join(root, "test", "images", distro+".Containerfile"), filepath.Join(root, "test", "images")).CombinedOutput(); err != nil {
		fmt.Printf("build image: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

// box is one fresh container per test.
type box struct {
	t    *testing.T
	name string
}

func newBox(t *testing.T) *box {
	t.Helper()
	name := fmt.Sprintf("msw-itest-%s-%d", distro, time.Now().UnixNano())
	out, err := exec.Command("podman", "run", "-d", "--name", name, "--systemd=always", "--tmpfs", "/tmp", "--security-opt", "label=disable",
		"-v", binary+":/usr/local/bin/msw:ro", image).CombinedOutput()
	if err != nil {
		t.Fatalf("podman run: %v\n%s", err, out)
	}
	b := &box{t: t, name: name}
	t.Cleanup(func() { _ = exec.Command("podman", "rm", "-f", "-t", "0", name).Run() })
	for range 60 {
		if o, _ := b.root("systemctl", "is-system-running"); strings.Contains(o, "running") || strings.Contains(o, "degraded") {
			break
		}
		time.Sleep(time.Second)
	}
	b.sh("mkdir -p ~/spec/layers ~/spec/files")
	return b
}

func (b *box) exec(user string, argv ...string) (string, int) {
	args := append([]string{"exec", "--user", user, "-w", "/home/tester/spec", "-e", "MSW_AUTO=1", "-e", "HOME=/home/tester", b.name}, argv...)
	cmd := exec.Command("podman", args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		b.t.Fatalf("podman exec: %v", err)
	}
	return out.String(), code
}

func (b *box) root(argv ...string) (string, int) { return b.exec("root", argv...) }

func (b *box) sh(script string) string {
	b.t.Helper()
	out, code := b.exec("tester", "bash", "-c", script)
	if code != 0 {
		b.t.Fatalf("sh %q: exit %d\n%s", script, code, out)
	}
	return out
}

func (b *box) write(rel, content string) {
	b.t.Helper()
	cmd := exec.Command("podman", "exec", "-i", "--user", "tester", b.name, "bash", "-c", "mkdir -p \"$(dirname ~/spec/"+rel+")\" && cat > ~/spec/"+rel)
	cmd.Stdin = strings.NewReader(content)
	if out, err := cmd.CombinedOutput(); err != nil {
		b.t.Fatalf("write %s: %v\n%s", rel, err, out)
	}
}

// spec writes host.yaml for this distro with the given body.
func (b *box) spec(body string) {
	b.write("host.yaml", "---\nkind: \"spec\"\nversion: 1\nmatch:\n  os: \"linux\"\n"+body)
}

func (b *box) msw(args ...string) (string, int) {
	return b.exec("tester", append([]string{"msw", "-s", "host.yaml"}, args...)...)
}

func (b *box) mustApply(args ...string) string {
	b.t.Helper()
	out, code := b.msw(append([]string{"apply", "-y"}, args...)...)
	if code != 0 {
		b.t.Fatalf("apply: exit %d\n%s", code, out)
	}
	b.idempotent()
	return out
}

func (b *box) idempotent() {
	b.t.Helper()
	out, code := b.msw("plan", "--detailed-exitcode")
	if code != 0 {
		b.t.Fatalf("plan after apply is not empty (exit %d)\n%s", code, out)
	}
}

func (b *box) installed(pkg string) bool {
	q := "dpkg-query -W -f '${Status}' " + pkg + " 2>/dev/null | grep -q 'install ok installed'"
	if distro == "fedora" {
		q = "rpm -q --whatprovides " + pkg + " >/dev/null 2>&1"
	}
	_, code := b.exec("tester", "bash", "-c", q)
	return code == 0
}
