package script

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"time"

	starjson "go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

const (
	maxOutput  = 4 << 20
	exitMemory = 9
	exitLost   = 1
)

// Child runs one program and does not return, if this process was started for that. Otherwise it does nothing. The main
// function of a program that offers the tool calls it first.
func Child() {
	if len(os.Args) != 2 || os.Args[1] != childArg {
		return
	}
	signal.Ignore(os.Interrupt) // a terminal sends it to the run and to its children, and the run decides
	go watchOwnMemory()
	from := newLines(os.Stdin, 0)
	var first begin
	if from.next(&first) != nil {
		os.Exit(exitLost)
	}
	// A parent that is gone closes the pipe. Then nobody waits for the program, also while it computes.
	type line struct {
		reply
		err error
	}
	replies := make(chan line)
	go func() {
		for {
			var l line
			if l.err = from.next(&l.reply); l.err != nil {
				os.Exit(exitLost)
			}
			replies <- l
		}
	}()
	output, err := run(first, func(calls []call) ([]result, error) {
		if err := send(os.Stdout, request{Calls: calls}); err != nil {
			return nil, err
		}
		got := (<-replies).Results
		if len(got) != len(calls) {
			return nil, errors.New("the run gave another number of results")
		}
		return got, nil
	})
	last := request{Done: true, Output: output}
	if err != nil {
		last.Error = err.Error()
	}
	if send(os.Stdout, last) != nil {
		os.Exit(exitLost)
	}
	os.Exit(0)
}

// watchOwnMemory ends the process when it has too much. The program cannot reach this.
func watchOwnMemory() {
	debug.SetMemoryLimit(maxMemory / 2) // it collects more often before it comes to that
	samples := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	for {
		metrics.Read(samples)
		if samples[0].Value.Uint64()-samples[1].Value.Uint64() > maxMemory {
			os.Exit(exitMemory)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// run runs a program. do makes calls.
func run(b begin, do func([]call) ([]result, error)) (output string, err error) {
	var printed strings.Builder
	thread := &starlark.Thread{Name: "script", Print: func(t *starlark.Thread, text string) {
		if printed.Len()+len(text) >= maxOutput {
			t.Cancel("it printed more than 4 MiB")
			return
		}
		printed.WriteString(text)
		printed.WriteByte('\n')
	}}
	thread.SetMaxExecutionSteps(maxSteps)
	thread.OnMaxSteps = func(t *starlark.Thread) { t.Cancel("it took more than a million steps") }

	one := func(name string, kwargs []starlark.Tuple) (starlark.Value, error) {
		args, err := argsOf(name, kwargs)
		if err != nil {
			return nil, err
		}
		got, err := do([]call{{name, args}})
		if err != nil {
			return nil, err
		}
		return valueOf(got[0]), nil
	}
	names := starlark.StringDict{}
	for _, name := range b.Tools {
		if !isIdentifier(name) {
			continue
		}
		names[name] = starlark.NewBuiltin(name, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if len(args) > 0 {
				return nil, fmt.Errorf("%s takes named arguments only", name)
			}
			return one(name, kwargs)
		})
	}
	names["json"] = starjson.Module
	names["call"] = starlark.NewBuiltin("call", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(args) != 1 {
			return nil, errors.New(`call takes the name of a tool, and then named arguments only`)
		}
		name, ok := starlark.AsString(args[0])
		if !ok {
			return nil, errors.New("the name of a tool is a string")
		}
		return one(name, kwargs)
	})
	names["together"] = starlark.NewBuiltin("together", func(_ *starlark.Thread, f *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var list starlark.Iterable
		if err := starlark.UnpackPositionalArgs(f.Name(), args, kwargs, 1, &list); err != nil {
			return nil, err
		}
		var calls []call
		for v := range starlark.Elements(list) {
			pair, ok := v.(starlark.Tuple)
			if !ok || len(pair) != 2 {
				return nil, errors.New(`together takes pairs such as ("read", {"path": "a"})`)
			}
			name, isName := starlark.AsString(pair[0])
			dict, isDict := pair[1].(*starlark.Dict)
			if !isName || !isDict {
				return nil, errors.New(`together takes pairs such as ("read", {"path": "a"})`)
			}
			one, err := argsOf(name, dict.Items())
			if err != nil {
				return nil, err
			}
			calls = append(calls, call{name, one})
		}
		if len(calls) == 0 {
			return starlark.NewList(nil), nil
		}
		got, err := do(calls)
		if err != nil {
			return nil, err
		}
		values := make([]starlark.Value, len(got))
		for i, g := range got {
			values[i] = valueOf(g)
		}
		return starlark.NewList(values), nil
	})

	_, err = starlark.ExecFileOptions(&syntax.FileOptions{Set: true, While: true, TopLevelControl: true, GlobalReassign: true}, thread, "script", b.Source, names)
	if at := (*starlark.EvalError)(nil); errors.As(err, &at) {
		err = errors.New(at.Backtrace())
	}
	return printed.String(), err
}

// argsOf gives named arguments as a JSON object. Its members are sorted, so the same call has the same text each time.
func argsOf(name string, kwargs []starlark.Tuple) ([]byte, error) {
	dict := starlark.NewDict(len(kwargs))
	for _, kv := range kwargs {
		if err := dict.SetKey(kv[0], kv[1]); err != nil {
			return nil, err
		}
	}
	text, err := starlark.Call(&starlark.Thread{}, starjson.Module.Members["encode"], starlark.Tuple{dict}, nil)
	if err != nil {
		return nil, fmt.Errorf("the arguments of %s: %w", name, err)
	}
	s, _ := starlark.AsString(text)
	return []byte(s), nil
}

func valueOf(r result) starlark.Value {
	return starlarkstruct.FromStringDict(starlark.String("result"), starlark.StringDict{
		"ok": starlark.Bool(r.OK), "unknown": starlark.Bool(r.Unknown), "text": starlark.String(r.Text),
	})
}

func isIdentifier(s string) bool {
	for i, r := range s {
		if r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return s != ""
}
