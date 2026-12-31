package runner

import (
	"io"
	"sync"
)

// RedactWriter masks secrets in streamed output before it reaches W. Each write is masked
// as it comes, so prompts without a newline still show; commands write a secret in one piece.
type RedactWriter struct {
	W      io.Writer
	Redact func(string) string

	mu sync.Mutex
}

func (r *RedactWriter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := string(p)
	if r.Redact != nil {
		s = r.Redact(s)
	}
	if _, err := io.WriteString(r.W, s); err != nil {
		return 0, err
	}
	return len(p), nil
}
