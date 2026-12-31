package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"

	"msw/internal/spec"
)

// PassResolver reads secrets from pass or passage. It runs the store directly, never through the
// logged runner, so values stay out of logs; prompts from gpg or age plugins reach the terminal.
type PassResolver struct {
	// Binary resolves pass or passage through config binaries and PATH.
	Binary func(name string) (string, error)
	// Stderr receives the store's own messages and prompts; nil discards them.
	Stderr io.Writer
	// Hold hides the progress line while the store may prompt.
	Hold func() (release func())
	// Sensitive receives every value read, for redaction.
	Sensitive func(string)
	Ctx       context.Context

	mu    sync.Mutex
	cache map[string][]byte
	calls int
}

// Calls counts store invocations, for tests.
func (p *PassResolver) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

var noKeyRe = regexp.MustCompile(`(?i)(decryption failed|no secret key|no identity matched|age: error|failed to decrypt|could not decrypt|gpg: public key decryption failed)`)

func (p *PassResolver) ResolveSecret(name string, s spec.Secret) (string, error) {
	out, err := p.show(s.Backend(), s.Path())
	if err != nil {
		return "", err
	}
	v, err := pick(out, s)
	if err != nil {
		return "", err
	}
	if p.Sensitive != nil && v != "" {
		p.Sensitive(v)
	}
	return v, nil
}

func (p *PassResolver) show(backend, path string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := backend + "\x00" + path
	if out, ok := p.cache[key]; ok {
		return out, nil
	}
	bin := backend
	if p.Binary != nil {
		b, err := p.Binary(backend)
		if err != nil {
			return nil, err
		}
		bin = b
	}
	if _, err := exec.LookPath(bin); err != nil {
		return nil, fmt.Errorf("%s is not installed", backend)
	}
	ctx := p.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if p.Hold != nil {
		defer p.Hold()()
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "show", "--", path)
	cmd.Stdin = os.Stdin
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if p.Stderr != nil {
		cmd.Stderr = io.MultiWriter(&stderr, p.Stderr)
	}
	p.calls++
	err := cmd.Run()
	msg := strings.TrimSpace(stderr.String())
	var ee *exec.ExitError
	switch {
	case err == nil:
	case strings.Contains(msg, "is not in the password store"):
		return nil, fmt.Errorf("%s: no entry %q", backend, path)
	case noKeyRe.MatchString(msg) || errors.As(err, &ee) && ee.ExitCode() == 2:
		return nil, fmt.Errorf("%w: %s %s: %s", spec.ErrNoKey, backend, path, firstLine(msg))
	default:
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s show %s: %s", backend, path, firstLine(msg))
	}
	if p.cache == nil {
		p.cache = map[string][]byte{}
	}
	p.cache[key] = stdout.Bytes()
	return stdout.Bytes(), nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func pick(out []byte, s spec.Secret) (string, error) {
	lines := strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
	switch {
	case s.Field != "":
		for _, l := range lines[1:] {
			k, v, ok := strings.Cut(l, ":")
			if ok && strings.EqualFold(strings.TrimSpace(k), s.Field) {
				return strings.TrimSpace(v), nil
			}
		}
		return "", fmt.Errorf("%s %s has no %q field", s.Backend(), s.Path(), s.Field)
	case s.Line > 0:
		if s.Line > len(lines) || s.Line == len(lines) && lines[s.Line-1] == "" {
			return "", fmt.Errorf("%s %s has no line %d", s.Backend(), s.Path(), s.Line)
		}
		return lines[s.Line-1], nil
	}
	return lines[0], nil
}
