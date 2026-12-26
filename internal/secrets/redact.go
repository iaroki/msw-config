package secrets

import (
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Placeholder replaces sensitive values in output.
const Placeholder = "(sensitive)"

// Redactor replaces known secret values in text. It is safe for concurrent use.
type Redactor struct {
	mu      sync.RWMutex
	secrets []string
}

// minLineSecret is the shortest line of a multi-line secret that is redacted on its own.
const minLineSecret = 8

// Add registers a secret; empty and whitespace-only values are ignored.
// The trimmed form and the long enough lines of a multi-line secret are registered too.
func (r *Redactor) Add(secret string) {
	forms := []string{secret, strings.TrimSpace(secret)}
	if strings.Contains(forms[1], "\n") {
		for line := range strings.SplitSeq(forms[1], "\n") {
			if line = strings.TrimSpace(line); len(line) >= minLineSecret {
				forms = append(forms, line)
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	next := slices.Clone(r.secrets)
	for _, s := range forms {
		if strings.TrimSpace(s) != "" && !slices.Contains(next, s) {
			next = append(next, s)
		}
	}
	r.secrets = next
}

// Redact replaces every occurrence of a registered secret with Placeholder.
// The union of all matches is replaced, so a longer secret is never partly
// revealed by a shorter overlapping one; adjacent matches become one placeholder.
func (r *Redactor) Redact(s string) string {
	if r == nil {
		return s
	}
	r.mu.RLock()
	secrets := r.secrets
	r.mu.RUnlock()
	var covered []bool
	for _, sec := range secrets {
		for i := 0; i <= len(s)-len(sec); {
			j := strings.Index(s[i:], sec)
			if j < 0 {
				break
			}
			if covered == nil {
				covered = make([]bool, len(s))
			}
			for k := i + j; k < i+j+len(sec); k++ {
				covered[k] = true
			}
			i += j + 1
		}
	}
	if covered == nil {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		start := i
		if covered[i] {
			for i < len(s) && covered[i] {
				i++
			}
			b.WriteString(Placeholder)
			continue
		}
		for i < len(s) && !covered[i] {
			i++
		}
		b.WriteString(s[start:i])
	}
	return b.String()
}

var credentialPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^/\s:@]*:)[^/\s@]+@`), "${1}" + Placeholder + "@"},
	{regexp.MustCompile(`(?i)\b(https?://)[^/\s:@]+@`), "${1}" + Placeholder + "@"},
	{regexp.MustCompile(`(?i)\b(authorization["']?\s*[:=]\s*["']?(?:(?:bearer|basic|token|bot)\s+)?)[^\s"',]+`), "${1}" + Placeholder},
	{regexp.MustCompile(`(?i)\b((?:private|job|deploy)-token["']?\s*[:=]\s*["']?)[^\s"',]+`), "${1}" + Placeholder},
}

// RedactURLCredentials hides URL passwords (scheme://user:pass@), HTTP(S) user
// names (https://token@host) and Authorization / PRIVATE-TOKEN header values.
func RedactURLCredentials(s string) string {
	for _, p := range credentialPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}
