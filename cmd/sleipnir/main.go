// Command sleipnir works with the runs of Sleipnir on this computer.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
)

// version is set when a release is built.
var version = "dev"

const usage = `sleipnir works with the runs of an agent on this computer.

  sleipnir undo --root <folder> --log <file>   puts back the files that a run has written
  sleipnir version                             says which version this is

Licensed under the Apache License 2.0.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := command(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// command runs one command and gives its exit code: 0 if all went well, 1 if something was not done, 2 if the command
// itself is wrong.
func command(ctx context.Context, args []string, out, errs io.Writer) int {
	if len(args) == 0 {
		_, _ = io.WriteString(errs, usage)
		return 2
	}
	switch args[0] {
	case "undo":
		return undo(ctx, args[1:], out, errs)
	case "version":
		_, _ = fmt.Fprintf(out, "sleipnir %s, Apache License 2.0\n", version)
		return 0
	case "help", "-h", "--help":
		_, _ = io.WriteString(out, usage)
		return 0
	}
	_, _ = fmt.Fprintf(errs, "sleipnir: there is no command %q\n\n%s", args[0], usage)
	return 2
}
