package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/raywcm/taskdock/internal/cli"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer cancel()
	err := cli.NewRoot().ExecuteContext(ctx)
	if err == nil {
		return
	}
	// An external signal cancels the context; interrupted attach/wait/logs -f
	// exit quietly like a normal detach instead of printing "context canceled".
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return
	}
	var exit *cli.ExitError
	if errors.As(err, &exit) {
		if exit.Err != nil {
			fmt.Fprintln(os.Stderr, "TaskDock:", cli.FormatError(exit.Err))
		}
		os.Exit(exit.Code)
	}
	fmt.Fprintln(os.Stderr, "TaskDock:", cli.FormatError(err))
	os.Exit(1)
}
