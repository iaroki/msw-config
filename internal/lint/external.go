package lint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

var parsableRe = regexp.MustCompile(`^(.+):(\d+):(\d+): \[(error|warning)\] (.*) \(([\w-]+)\)$`)

// RunYamllint lints files with the yamllint binary and returns the problems
// per file. Every requested file has an entry, possibly empty.
func RunYamllint(ctx context.Context, bin, configPath string, files []string) (map[string][]Problem, error) {
	out := make(map[string][]Problem, len(files))
	for _, f := range files {
		out[f] = nil
	}
	if len(files) == 0 {
		return out, nil
	}
	args := []string{"-f", "parsable"}
	if configPath != "" {
		args = append(args, "-c", configPath)
	}
	args = append(append(args, "--"), files...)
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	// Exit 1 and 2 report problems on stdout; a crash also exits 1, but with a traceback on stderr.
	var exitErr *exec.ExitError
	if err != nil && !(errors.As(err, &exitErr) && (exitErr.ExitCode() == 1 || exitErr.ExitCode() == 2) && stderr.Len() == 0) {
		return nil, fmt.Errorf("yamllint: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	for l := range strings.SplitSeq(stdout.String(), "\n") {
		if l == "" {
			continue
		}
		m := parsableRe.FindStringSubmatch(l)
		if m == nil {
			return nil, fmt.Errorf("yamllint: unexpected output %q", l)
		}
		line, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		out[m[1]] = append(out[m[1]], Problem{Line: line, Col: col, Level: m[4], Msg: m[5], Rule: m[6]})
	}
	if err != nil && stdout.Len() == 0 {
		return nil, fmt.Errorf("yamllint: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
