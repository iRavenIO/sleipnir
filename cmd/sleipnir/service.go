package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	odin "github.com/iRavenIO/odin/pkg/version"

	"github.com/iRavenIO/sleipnir/internal/app"
)

// serve runs a part of the service until it is done or a signal comes.
func serve(ctx context.Context, name string, std streams) int {
	return inService(ctx, std, func(ctx context.Context) error { return app.Run(ctx, name) })
}

// restored tells the service that its stores were put back from a copy.
func restored(ctx context.Context, args []string, std streams) int {
	f := flag.NewFlagSet("restored", flag.ContinueOnError)
	f.SetOutput(std.errs)
	before := f.String("before", "", "when they were put back: `now`, or a time such as 2027-01-31T08:00:00Z")
	if err := f.Parse(args); err != nil {
		return 2
	}
	at, err := time.Now(), error(nil)
	if *before != "now" {
		at, err = time.Parse(time.RFC3339, *before)
	}
	if err != nil || f.NArg() > 0 || at.After(time.Now()) {
		_, _ = fmt.Fprintln(std.errs, "sleipnir: --before needs now, or a time that is over, such as 2027-01-31T08:00:00Z")
		return 2
	}
	return inService(ctx, std, func(ctx context.Context) error { return app.Restored(ctx, at) })
}

func inService(ctx context.Context, std streams, do func(ctx context.Context) error) int {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-std.signals:
			stop()
		case <-ctx.Done():
		}
	}()
	err := do(ctx)
	if err == nil {
		return 0
	}
	_, _ = fmt.Fprintln(std.errs, "sleipnir:", err)
	if errors.Is(err, app.ErrRefused) {
		return odin.ExitRefused
	}
	return 1
}
