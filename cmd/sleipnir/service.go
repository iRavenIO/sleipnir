package main

import (
	"context"
	"errors"
	"fmt"

	odin "github.com/iRavenIO/odin/pkg/version"

	"github.com/iRavenIO/sleipnir/internal/app"
)

// serve runs a part of the service until it is done or a signal comes.
func serve(ctx context.Context, name string, std streams) int {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-std.signals:
			stop()
		case <-ctx.Done():
		}
	}()
	err := app.Run(ctx, name)
	if err == nil {
		return 0
	}
	_, _ = fmt.Fprintln(std.errs, "sleipnir:", err)
	if errors.Is(err, app.ErrRefused) {
		return odin.ExitRefused
	}
	return 1
}
