package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool/files"
)

// undo puts back the files of a run. The folder comes from the flag and never from the log, because whoever can change a
// log could name another folder in it.
func undo(ctx context.Context, args []string, out, errs io.Writer) int {
	flags := flag.NewFlagSet("undo", flag.ContinueOnError)
	flags.SetOutput(errs)
	root := flags.String("root", "", "the folder that the run worked in")
	file := flags.String("log", "", "the log of the run, <folder>/<run>.jsonl")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	run, isLog := strings.CutSuffix(filepath.Base(*file), ".jsonl")
	if *root == "" || !isLog || flags.NArg() > 0 {
		_, _ = fmt.Fprintln(errs, "sleipnir undo: give --root with a folder and --log with a file that ends in .jsonl. End the run first.")
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(errs, "sleipnir undo: %v\n", err)
		return 1
	}
	store, err := log.OpenFile(ctx, filepath.Dir(*file), run)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = store.Close() }()
	entries, err := store.Read(ctx, 1)
	if err != nil {
		return fail(err)
	}
	folder, err := files.Open(*root, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = folder.Close() }()
	list, err := folder.Undo(ctx, entries, store)
	left := 0
	for _, u := range list {
		if u.Err != nil {
			left++
			_, _ = fmt.Fprintf(errs, "left as it is: %q: %v\n", u.Path, u.Err)
			continue
		}
		_, _ = fmt.Fprintf(out, "put back: %q\n", u.Path)
	}
	if err != nil {
		return fail(err)
	}
	if left > 0 {
		return 1
	}
	if len(list) == 0 {
		_, _ = fmt.Fprintln(out, "The run has written no file.")
	}
	return 0
}
