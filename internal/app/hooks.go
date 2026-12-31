package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"msw/internal/config"
	"msw/internal/secrets"
	"msw/internal/source"
	"msw/internal/spec"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

// Hooks wire remote sources and SOPS secrets into a run.
type Hooks struct {
	Resolver   *source.Resolver
	Decryptor  *secrets.Decryptor
	StateCodec *StateCodec
	secrets    *secretsImpl
	redactor   *secrets.Redactor
	hold       func() func()
}

// NewHooks builds the source resolver and secret handling from a resolved config; warnings go to warn.
func NewHooks(f Flags, r *config.Resolved, warn io.Writer) (*Hooks, error) {
	c := r.Config
	dec := &secrets.Decryptor{}
	if c.Secrets.Enabled {
		dec = secrets.NewDecryptor(c.Secrets.SopsAgeKeyFile)
	}
	ttl := time.Duration(c.Sources.RefTTL) * time.Second
	if c.Sources.RefTTL == 0 {
		ttl = -1
	}
	cwd, _ := os.Getwd()
	red := &secrets.Redactor{}
	codec := &StateCodec{dec: dec}
	if err := codec.SetUnencryptedRegex(c.State.UnencryptedRegex); err != nil {
		return nil, err
	}
	return &Hooks{
		Resolver: source.New(source.Options{
			CacheDir:   CacheDir(r),
			RefTTL:     ttl,
			Refresh:    f.Refresh,
			Offline:    f.Offline,
			Allow:      c.Sources.Allow,
			HTTPClient: &http.Client{Timeout: 5 * time.Minute},
			Pins:       f.Pins,
			Getenv:     os.Getenv,
			Warn:       func(s string) { fmt.Fprintln(warn, "warning: "+s) },
			Base:       cwd,
		}),
		Decryptor:  dec,
		StateCodec: codec,
		secrets:    &secretsImpl{dec: dec, red: red},
		redactor:   red,
	}, nil
}

// HooksFor builds hooks from the user config alone, for commands that run without a spec.
func HooksFor(f Flags, warn io.Writer) (*Hooks, *config.Resolved, error) {
	r, err := UserConfig(f)
	if err != nil {
		return nil, nil, err
	}
	h, err := NewHooks(f, r, warn)
	if err != nil {
		return nil, nil, err
	}
	return h, r, nil
}

// PassResolver reads pass and passage secrets for a run; the progress line set up later is held through Hold.
func (h *Hooks) PassResolver(ctx context.Context, r *config.Resolved, stderr io.Writer) *secrets.PassResolver {
	c := r.Config
	p := &secrets.PassResolver{
		Ctx:    ctx,
		Stderr: stderr,
		Binary: func(name string) (string, error) {
			b, err := c.ResolveBinary(name, os.Getenv)
			return b.Path, err
		},
		Sensitive: h.redactor.Add,
	}
	p.Hold = func() func() {
		if h.hold != nil {
			return h.hold()
		}
		return func() {}
	}
	return p
}

// SetHold makes password store prompts hide the progress line.
func (h *Hooks) SetHold(hold func() func()) { h.hold = hold }

// Redact hides decrypted values and URL credentials.
func (h *Hooks) Redact(s string) string {
	return secrets.RedactURLCredentials(h.redactor.Redact(s))
}

// CacheDir is the remote source snapshot cache of a resolved config.
func CacheDir(r *config.Resolved) string { return config.ExpandPath(r.Config.Sources.CacheDir) }

func remoteStatePath(ri spec.RemoteInfo) string { return source.StatePath(stateDir(), ri) }

func restyle(data []byte) ([]byte, error) {
	t, err := ytree.Parse("", data)
	if err != nil {
		return nil, err
	}
	return yamlout.Marshal(t), nil
}

type secretsImpl struct {
	dec    *secrets.Decryptor
	red    *secrets.Redactor
	once   sync.Once
	key    []byte
	keyErr error
}

func (s *secretsImpl) IsSops(path string, data []byte) bool { return secrets.IsSopsFile(path, data) }

func (s *secretsImpl) DecryptFile(path string, data []byte) ([]byte, error) {
	return secrets.DecryptFile(s.dec, path, data)
}

func (s *secretsImpl) HMAC(data []byte) (string, bool) {
	s.once.Do(func() { s.key, s.keyErr = secrets.LoadOrCreateHMACKey(filepath.Join(stateDir(), "hmac.key")) })
	if s.keyErr != nil {
		return "", false
	}
	return secrets.HMAC(s.key, data), true
}

func (s *secretsImpl) AddSensitive(v string) { s.red.Add(v) }

// StateCodec encrypts state and saved plans. It escapes nested keys that the unencrypted
// regex would otherwise leave in plaintext, because sops tests the regex against every key on a value's path.
type StateCodec struct {
	dec    *secrets.Decryptor
	regex  string
	re     *regexp.Regexp
	rotate bool
}

// SetUnencryptedRegex sets which state keys stay in plaintext when the state is encrypted.
func (c *StateCodec) SetUnencryptedRegex(regex string) error {
	re, err := regexp.Compile(regex)
	if err != nil {
		return fmt.Errorf("state.unencrypted_regex: %w", err)
	}
	c.regex, c.re = regex, re
	return nil
}

func (c *StateCodec) Encrypt(plain, prev []byte, path string) ([]byte, error) {
	t, err := ytree.Parse(path, plain)
	if err != nil {
		return nil, err
	}
	escapeKeys(t, 0, c.re, true)
	return secrets.EncryptYAML(yamlout.Marshal(t), prev, secrets.EncryptOptions{FilePath: path, UnencryptedRegex: c.regex, Rotate: c.rotate})
}

func (c *StateCodec) Decrypt(data []byte, path string) ([]byte, error) {
	plain, err := secrets.DecryptYAML(c.dec, path, data)
	if err != nil {
		return nil, err
	}
	t, err := ytree.Parse(path, plain)
	if err != nil {
		return nil, err
	}
	escapeKeys(t, 0, c.re, false)
	return yamlout.Marshal(t), nil
}

func escapeKeys(n *ytree.Node, depth int, re *regexp.Regexp, escape bool) {
	switch {
	case n.IsMap():
		for _, e := range n.Entries {
			if depth > 0 {
				switch {
				case escape && (re.MatchString(e.Key) || strings.HasPrefix(e.Key, "~")):
					e.Key = "~" + e.Key
				case !escape && strings.HasPrefix(e.Key, "~"):
					e.Key = e.Key[1:]
				}
			}
			escapeKeys(e.Value, depth+1, re, escape)
		}
	case n.IsSeq():
		for _, it := range n.Items {
			escapeKeys(it, depth+1, re, escape)
		}
	}
}

// SetRotate makes the next state write use a fresh data key.
func (s *Session) SetRotate() { s.Hooks.StateCodec.rotate = true }
