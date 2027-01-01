// Command sleipnir works with the runs of Sleipnir on this computer.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"github.com/iRavenIO/sleipnir/internal/app"
	"github.com/iRavenIO/sleipnir/tool/script"
)

// version is set when a release is built.
var version = "dev"

const usage = `sleipnir works with the runs of an agent on this computer.

  sleipnir run --task <text> --root <folder>   starts a run, or goes on with one
  sleipnir undo --root <folder> --log <file>   puts back the files that a run has written
  sleipnir version                             says which version this is

As a part of Odin, with its settings in the environment:

  sleipnir api                                 answers the requests of the service
  sleipnir work                                holds runs and takes their turns
  sleipnir restored --before <time>            says that its stores were put back from a copy
  sleipnir migrate                             brings its tables and streams up to date

sleipnir run --help names all flags.

Licensed under the Apache License 2.0.
`

// streams are what a command reads and writes.
type streams struct {
	in         io.Reader
	out, errs  io.Writer
	isTerminal bool             // whether a person sits at the input
	signals    <-chan os.Signal // interrupt and terminate
}

func main() {
	script.Child()
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	os.Exit(command(context.Background(), os.Args[1:], streams{
		in: os.Stdin, out: os.Stdout, errs: os.Stderr, isTerminal: term.IsTerminal(int(os.Stdin.Fd())), signals: signals,
	}))
}

// command runs one command and gives its exit code: 0 if all went well, 1 if something was not done, 2 if the command
// itself is wrong. The command run has more of them.
func command(ctx context.Context, args []string, std streams) int {
	out, errs := std.out, std.errs
	if len(args) == 0 {
		_, _ = io.WriteString(errs, usage)
		return 2
	}
	switch args[0] {
	case "run":
		return run(ctx, args[1:], std)
	case "undo":
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		go func() {
			select {
			case <-std.signals:
				stop()
			case <-ctx.Done():
			}
		}()
		return undo(ctx, args[1:], out, errs)
	case "restored":
		return restored(ctx, args[1:], std)
	case app.Migrate, app.API, app.Work:
		if len(args) > 1 {
			break
		}
		return serve(ctx, args[0], std)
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
