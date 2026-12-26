package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"msw/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The first Ctrl-C cancels the run cleanly; restoring the default handler lets a second one end it at once.
	go func() {
		<-ctx.Done()
		stop()
	}()
	code := cli.Execute(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
