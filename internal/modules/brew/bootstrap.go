package brew

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"msw/internal/modules"
	"msw/internal/runner"
)

// DefaultInstallerURL is the official Homebrew installer; "{ref}" is a git ref of Homebrew/install.
const DefaultInstallerURL = "https://raw.githubusercontent.com/Homebrew/install/{ref}/install.sh"

var refPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

const maxInstallerSize = 4 << 20

func (m *Mod) installerURL(rt *modules.Runtime) (string, error) {
	ref := "HEAD"
	if rt.Config != nil && rt.Config.Brew.InstallerRef != "" {
		ref = rt.Config.Brew.InstallerRef
	}
	if !refPattern.MatchString(ref) || strings.Contains(ref, "..") {
		return "", fmt.Errorf("brew.installer_ref %q is not a valid git ref", ref)
	}
	tmpl := m.InstallerURL
	if tmpl == "" {
		tmpl = DefaultInstallerURL
	}
	return strings.ReplaceAll(tmpl, "{ref}", ref), nil
}

func (m *Mod) bootstrap(ctx context.Context, rt *modules.Runtime) error {
	if rt.Facts.OS == "darwin" {
		if err := m.ensureCLT(ctx, rt); err != nil {
			return err
		}
	}
	script := "install.sh"
	if !rt.Opts.DryRun {
		f, err := m.download(ctx, rt)
		if err != nil {
			return err
		}
		defer os.Remove(f) //nolint:errcheck
		script = f
	}
	cmd := runner.Cmd{Argv: []string{"/bin/bash", script}, Env: []string{"NONINTERACTIVE=1"}, Mutates: true, Stream: true}
	if _, err := rt.Run.Run(ctx, cmd); err != nil {
		return fmt.Errorf("run the Homebrew installer: %w", err)
	}
	if rt.Opts.DryRun {
		return nil
	}
	m.bin = ""
	bin, ok := m.Locate(rt)
	if !ok {
		return errors.New("the Homebrew installer finished, but brew is not in PATH or a known location")
	}
	rt.Notice("Homebrew installed. Add it to your shell profile: eval \"$(%s shellenv)\"", bin)
	return nil
}

func (m *Mod) download(ctx context.Context, rt *modules.Runtime) (string, error) {
	url, err := m.installerURL(rt)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	client := rt.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download Homebrew installer: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxInstallerSize+1))
	if err != nil {
		return "", fmt.Errorf("download %s: %w", url, err)
	}
	if len(body) > maxInstallerSize {
		return "", fmt.Errorf("download %s: installer is larger than %d bytes", url, maxInstallerSize)
	}
	if !bytes.HasPrefix(body, []byte("#!")) {
		return "", fmt.Errorf("download %s: not a shell script", url)
	}
	f, err := os.CreateTemp("", "msw-brew-install-*.sh")
	if err != nil {
		return "", err
	}
	if _, err := f.Write(body); err != nil {
		f.Close()           //nolint:errcheck
		os.Remove(f.Name()) //nolint:errcheck
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name()) //nolint:errcheck
		return "", err
	}
	return f.Name(), nil
}

func (m *Mod) cltInstalled(ctx context.Context, rt *modules.Runtime) bool {
	_, err := rt.Run.Run(ctx, runner.Cmd{Argv: []string{"xcode-select", "-p"}})
	return err == nil
}

// ensureCLT makes sure the Xcode Command Line Tools exist; only interactive runs start their installer.
func (m *Mod) ensureCLT(ctx context.Context, rt *modules.Runtime) error {
	if m.cltInstalled(ctx, rt) {
		return nil
	}
	if !rt.Opts.Interactive {
		return errors.New("the Xcode Command Line Tools are missing: run \"xcode-select --install\", finish the installer, then run msw again")
	}
	if _, err := rt.Run.Run(ctx, runner.Cmd{Argv: []string{"xcode-select", "--install"}, Mutates: true}); err != nil {
		return fmt.Errorf("start the Command Line Tools installer: %w", err)
	}
	if rt.Opts.DryRun {
		return nil
	}
	interval, timeout := m.PollInterval, m.PollTimeout
	if interval <= 0 {
		interval = 10 * time.Second // 10s
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute // 30m
	}
	if rt.Log != nil {
		rt.Log.Info("waiting for the Command Line Tools installer to finish")
	}
	deadline := time.Now().Add(timeout)
	for !m.cltInstalled(ctx, rt) {
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for the Command Line Tools installer")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	return nil
}
