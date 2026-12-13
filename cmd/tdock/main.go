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
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	if err := cli.NewRoot().ExecuteContext(ctx); err != nil {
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
}
