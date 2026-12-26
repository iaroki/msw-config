package buildinfo

import (
	"fmt"
	"runtime"
)

// Set at build time via -ldflags "-X msw/internal/buildinfo.Version=...".
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

func String() string {
	return fmt.Sprintf("msw %s (commit %s, built %s) %s %s/%s",
		Version, Commit, Date, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
