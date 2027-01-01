// Package script gives a run a tool that runs a program of the model. The program is written in Starlark, and the only
// thing it can reach is the tools of the run.
//
// Starlark cannot bound its memory, so a program runs in a child process: the same executable, with an empty
// environment and two pipes. It asks for a call over one pipe and reads the result from the other. The calls themselves
// are made by the run, which checks and logs each one.
package script

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

const (
	maxSource  = 64 << 10
	maxSteps   = 1_000_000
	maxMemory  = 256 << 20
	maxMessage = 32 << 20 // of the child
	lookEvery  = 20 * time.Millisecond
)

// childArg is the only argument of the child.
const childArg = "sleipnir-script-child"

// begin is the first message to the child.
type begin struct {
	Source string   `json:"source"`
	Tools  []string `json:"tools"`
}

// The messages after it. The child sends requests until one of them has Done, and each of the others gets one reply.
type (
	request struct {
		Calls  []call `json:"calls,omitzero"`
		Done   bool   `json:"done,omitzero"`
		Output string `json:"output,omitzero"`
		Error  string `json:"error,omitzero"` // why the script ended before its last line
	}
	call struct {
		Tool string         `json:"tool"`
		Args jsontext.Value `json:"args"`
	}
	reply struct {
		Results []result `json:"results"`
	}
	result struct {
		OK      bool   `json:"ok"`
		Unknown bool   `json:"unknown"`
		Text    string `json:"text"`
	}
)

// Tool runs the programs.
type Tool struct {
	program string
	tools   []string
}

// New makes the tool. program is the path of an executable whose main function begins with Child, as a rule that of
// os.Executable. tools are the names of the tools of the run.
func New(program string, tools []string) *Tool { return &Tool{program, tools} }

// Name is tool.ScriptName.
func (*Tool) Name() string { return tool.ScriptName }

// Description tells the model what it can write.
func (*Tool) Description() string {
	return `Runs a program in Starlark, a small language that looks like Python. Use it for many calls or large results: only what the program prints comes back to you. It does not pay for two or three calls.
A tool is a function with named arguments, such as read(path="a.txt"). A tool whose name is no identifier is called with call("its-name", path="a.txt"). together([("read", {"path": "a"}), ("read", {"path": "b"})]) makes several calls, those that only read side by side, and gives a list of results.
Each result has ok, text and unknown. A call that fails does not end the program: look at ok. unknown means that nobody knows whether the call has done its work.
There are if, for, while, def, lists, dicts, sets and json.decode and json.encode. There is no import, no class, no exception, no file, no network and no clock.`
}

// Schema has the source alone.
func (*Tool) Schema() jsontext.Value {
	return jsontext.Value(`{"type":"object","properties":{"source":{"type":"string","description":"The program. It has at most 64 KiB."}},"required":["source"],"additionalProperties":false}`)
}

// Effect is that of a tool that does nothing but make calls.
func (*Tool) Effect() log.Effect { return log.EffectOuter }

// Run starts a child for one program. After a crash the same program runs again from its beginning and gets the results
// of the calls that are over from the log.
func (t *Tool) Run(ctx context.Context, c tool.Call) (tool.Result, error) {
	var args struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(c.Args, &args); err != nil || args.Source == "" {
		return tool.Result{}, &tool.Failed{Text: "The argument source is missing."}
	}
	if len(args.Source) > maxSource {
		return tool.Result{}, &tool.Failed{Text: "The program has more than 64 KiB. It was not run."}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.program, childArg)
	cmd.Env = []string{}
	cmd.Dir = string(filepath.Separator)
	in, err := cmd.StdinPipe()
	if err != nil {
		return tool.Result{}, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return tool.Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return tool.Result{}, fmt.Errorf("the child for the program: %w", err)
	}
	var tooLarge atomic.Bool
	go func() {
		for tick := time.NewTicker(lookEvery); ; {
			select {
			case <-ctx.Done():
				tick.Stop()
				return
			case <-tick.C:
				if memoryOf(cmd.Process.Pid) > maxMemory {
					tooLarge.Store(true)
					cancel()
				}
			}
		}
	}()
	last, err := talk(ctx, c, in, out, begin{args.Source, t.tools})
	_ = in.Close()
	var stopped *innerError
	if err != nil {
		cancel()
	}
	exit := cmd.Wait()
	switch {
	case errors.As(err, &stopped):
		return tool.Result{}, stopped.error
	case err == nil:
		return finish(last)
	case tooLarge.Load(), cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == exitMemory:
		return tool.Result{}, &tool.Failed{Text: "The program used more than 256 MiB of memory and was stopped. The calls that it made before that have run."}
	}
	return tool.Result{}, fmt.Errorf("the child for the program stopped: %w, %v", err, exit)
}

// innerError is an error of the run itself, which has to stop.
type innerError struct{ error }

// talk answers the requests of the child until it is done.
func talk(ctx context.Context, c tool.Call, in io.Writer, out io.Reader, first begin) (request, error) {
	if err := send(in, first); err != nil {
		return request{}, err
	}
	lines := newLines(out, maxMessage)
	for {
		var r request
		if err := lines.next(&r); err != nil || r.Done {
			return r, err
		}
		calls := make([]tool.InnerCall, len(r.Calls))
		for i, one := range r.Calls {
			calls[i] = tool.InnerCall{Tool: one.Tool, Args: one.Args}
		}
		got, err := c.Together(ctx, calls)
		if err != nil {
			return request{}, &innerError{err}
		}
		answer := reply{make([]result, len(got))}
		for i, g := range got {
			answer.Results[i] = result{g.Outcome == log.OutcomeOK, g.Outcome == log.OutcomeUnknown, g.Text}
		}
		if err := send(in, answer); err != nil {
			return request{}, err
		}
	}
}

func finish(r request) (tool.Result, error) {
	if r.Error != "" {
		text := "The program ended with an error: " + r.Error + "\nThe calls that it made before that have run."
		if r.Output != "" {
			text += " It had printed:\n" + r.Output
		}
		return tool.Result{}, &tool.Failed{Text: text}
	}
	if r.Output == "" {
		return tool.Result{Text: "The program has ended and printed nothing."}, nil
	}
	return tool.Result{Text: r.Output}, nil
}

func send(w io.Writer, message any) error {
	data, err := json.Marshal(message, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// lines reads messages, each on a line of its own.
type lines struct {
	src  *bufio.Reader
	most int
}

func newLines(r io.Reader, most int) *lines { return &lines{bufio.NewReaderSize(r, 64<<10), most} }

func (l *lines) next(message any) error {
	var data []byte
	for {
		part, err := l.src.ReadSlice('\n')
		data = append(data, part...)
		if l.most > 0 && len(data) > l.most {
			return errors.New("a message is too long")
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(bytes.TrimSuffix(data, []byte("\n")), message)
	}
}
