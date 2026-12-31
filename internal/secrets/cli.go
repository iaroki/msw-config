package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"msw/internal/spec"
)

// sops exit codes (cmd/sops/codes).
const (
	exitCouldNotRetrieveKey = 128
	exitFileNotModified     = 200
)

// CLI runs the sops binary for authoring commands.
// Each command runs in the target file's directory, so sops finds the
// .sops.yaml above the file, as EncryptYAML does.
type CLI struct {
	// Bin is the sops executable; empty means "sops" from PATH.
	Bin string
	// Config, when set, is passed as --config instead of the .sops.yaml lookup.
	Config string
	// Env is appended to the current environment.
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Encrypt runs sops encrypt. With inPlace the file is rewritten and nil is returned;
// otherwise the encrypted document is returned.
func (c *CLI) Encrypt(ctx context.Context, file string, inPlace bool) ([]byte, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	if inPlace {
		_, err = c.output(ctx, abs, nil, "encrypt", "--in-place", abs)
		return nil, err
	}
	return c.output(ctx, abs, nil, "encrypt", abs)
}

// EncryptData encrypts plain as if it were the file at name, so the .sops.yaml rules for name apply.
// The plaintext goes through stdin and never touches the disk.
func (c *CLI) EncryptData(ctx context.Context, name string, plain []byte) ([]byte, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	return c.output(ctx, abs, plain, "encrypt", "--filename-override", abs)
}

// Edit runs sops edit attached to Stdin, Stdout and Stderr. An unchanged file is not an error.
func (c *CLI) Edit(ctx context.Context, file string) error {
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	cmd, err := c.command(ctx, abs, "edit", abs)
	if err != nil {
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	err = cmd.Run()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == exitFileNotModified {
		return nil
	}
	return wrapExit(err, nil)
}

// Set stores value as a string at keyPath (see SopsKeyPath). The value goes
// through stdin, never argv.
func (c *CLI) Set(ctx context.Context, file, keyPath string, value []byte) error {
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	if !utf8.Valid(value) {
		return errors.New("sops set: the value is not valid UTF-8")
	}
	enc, err := json.Marshal(string(value))
	if err != nil {
		return err
	}
	_, err = c.output(ctx, abs, enc, "set", "--value-stdin", abs, keyPath)
	return err
}

// Rotate runs sops rotate -i, generating a new data key.
func (c *CLI) Rotate(ctx context.Context, file string) error {
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	_, err = c.output(ctx, abs, nil, "rotate", "--in-place", abs)
	return err
}

// UpdateKeys runs sops updatekeys -y, applying recipient changes from .sops.yaml.
func (c *CLI) UpdateKeys(ctx context.Context, file string) error {
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	_, err = c.output(ctx, abs, nil, "updatekeys", "--yes", abs)
	return err
}

// Decrypt runs sops decrypt and returns the plaintext.
func (c *CLI) Decrypt(ctx context.Context, file string) ([]byte, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	return c.output(ctx, abs, nil, "decrypt", abs)
}

// DecryptData decrypts data passed on stdin, in the given store format.
func (c *CLI) DecryptData(ctx context.Context, format string, data []byte) ([]byte, error) {
	return c.output(ctx, "", data, "decrypt", "--input-type", format, "--output-type", format)
}

// SopsKeyPath renders a key path in sops' index syntax: ["secrets"]["name"].
func SopsKeyPath(path ...string) string {
	var b strings.Builder
	for _, p := range path {
		q := `"`
		if strings.Contains(p, `"`) {
			q = "'"
		}
		b.WriteString("[" + q + p + q + "]")
	}
	return b.String()
}

func (c *CLI) command(ctx context.Context, file string, args ...string) (*exec.Cmd, error) {
	bin := c.Bin
	if bin == "" {
		bin = "sops"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("sops CLI not found (%w); install it, for example with \"brew install sops\"", err)
	}
	if c.Config != "" {
		args = append([]string{"--config", c.Config}, args...)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	if file != "" {
		dir := filepath.Dir(file)
		for !isDir(dir) && filepath.Dir(dir) != dir {
			dir = filepath.Dir(dir)
		}
		if isDir(dir) {
			cmd.Dir = dir
		}
	}
	cmd.Env = append(withoutBlankKeyCommands(os.Environ()), c.Env...)
	return cmd, nil
}

// keyCommands make sops panic when set but blank, instead of being ignored.
var keyCommands = []string{"SOPS_AGE_KEY_CMD", "SOPS_AGE_SSH_PRIVATE_KEY_CMD"}

func withoutBlankKeyCommands(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if slices.Contains(keyCommands, k) && strings.TrimSpace(v) == "" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func (c *CLI) output(ctx context.Context, file string, stdin []byte, args ...string) ([]byte, error) {
	cmd, err := c.command(ctx, file, args...)
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if c.Stderr != nil {
		cmd.Stderr = io.MultiWriter(&stderr, c.Stderr)
	}
	cmd.Stdin = c.Stdin
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if err := cmd.Run(); err != nil {
		return nil, wrapExit(err, stderr.Bytes())
	}
	return stdout.Bytes(), nil
}

func wrapExit(err error, stderr []byte) error {
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(stderr))
	if msg == "" {
		msg = err.Error()
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == exitCouldNotRetrieveKey {
		return &keyError{msg: msg, err: err}
	}
	return fmt.Errorf("sops: %s (%w)", msg, err)
}

// keyError is a failure to obtain the data key; it matches spec.ErrNoKey.
type keyError struct {
	msg string
	err error
}

func (e *keyError) Error() string   { return e.msg }
func (e *keyError) Unwrap() []error { return []error{spec.ErrNoKey, e.err} }

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
