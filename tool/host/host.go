// Package host holds the tools that the program has which started this one.
package host

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

// Prefix begins the name of each tool of the host, so none can stand in for another tool.
const Prefix = "host__"

var goodName = regexp.MustCompile(`^host__[a-zA-Z0-9_-]{1,58}$`)

const (
	defaultTimeout = 300
	maxTimeout     = 1800
)

// Spec is a tool as the host describes it.
type Spec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      jsontext.Value `json:"schema"`
	Effect      log.Effect     `json:"effect"`
	// Outside says that the tool reads what strangers write or reaches places outside. Its result marks the run, and after
	// a mark a call of it needs a yes.
	Outside bool `json:"outside"`
	// Recover says that the host can tell by the name of a call what became of it.
	Recover        bool `json:"recover"`
	TimeoutSeconds int  `json:"timeout_seconds"`
}

// Read reads a list of tools.
func Read(data []byte) ([]Spec, error) {
	var specs []Spec
	if err := json.Unmarshal(data, &specs, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for i := range specs {
		s := &specs[i]
		if s.TimeoutSeconds == 0 {
			s.TimeoutSeconds = defaultTimeout
		}
		var schema struct {
			Type string `json:"type"`
		}
		switch {
		case !goodName.MatchString(s.Name):
			return nil, fmt.Errorf("the name %.80q is not %s and then 1 to 58 letters, digits, _ or -", s.Name, Prefix)
		case names[s.Name]:
			return nil, fmt.Errorf("two tools have the name %s", s.Name)
		case s.Description == "":
			return nil, fmt.Errorf("%s has no description", s.Name)
		case s.Schema.Kind() != '{' || json.Unmarshal(s.Schema, &schema) != nil || schema.Type != "object":
			return nil, fmt.Errorf("the schema of %s does not describe an object", s.Name)
		case s.Effect != log.EffectRead && s.Effect != log.EffectRepeat && s.Effect != log.EffectOnce:
			return nil, fmt.Errorf("the effect of %s is read, repeat or once", s.Name)
		case s.TimeoutSeconds < 0 || s.TimeoutSeconds > maxTimeout:
			return nil, fmt.Errorf("timeout_seconds of %s is 1 to %d", s.Name, maxTimeout)
		}
		names[s.Name] = true
	}
	return specs, nil
}

// Method is what the host is asked for.
type Method string

const (
	// MethodTool runs a call.
	MethodTool Method = "tool"
	// MethodOutcome asks what became of a call that was sent before this program stopped. The host runs nothing.
	MethodOutcome Method = "outcome"
)

// Request is one question to the host.
type Request struct {
	Method Method         `json:"method"`
	Call   string         `json:"call,omitzero"` // the name of the call. The same name twice is the same step
	Tool   string         `json:"tool,omitzero"`
	Args   jsontext.Value `json:"args,omitzero"`
}

// Outcome says what became of a call.
type Outcome string

const (
	// Done means that the tool has done it. The text is its result.
	Done Outcome = "done"
	// Failed means that the call failed and changed nothing. The text is for the model.
	Failed Outcome = "error"
	// Unknown means that nobody knows.
	Unknown Outcome = "unknown"
)

// Answer is what the host says.
type Answer struct {
	Outcome Outcome `json:"outcome"`
	Text    string  `json:"text,omitzero"`
}

// ErrNotSent says that the host never saw a request.
var ErrNotSent = errors.New("the program that has this tool cannot be reached")

// Asker sends a request to the host and waits for the answer. Its error is ErrNotSent if nothing was sent.
type Asker func(ctx context.Context, r Request) (Answer, error)

// Tool is a tool of the host.
type Tool struct {
	spec Spec
	ask  Asker
}

var (
	_ tool.Tool      = (*Tool)(nil)
	_ tool.Recoverer = (*Tool)(nil)
	_ tool.Outward   = (*Tool)(nil)
)

// Tools makes the tools of a list that Read gave.
func Tools(specs []Spec, ask Asker) []tool.Tool {
	var out []tool.Tool
	for _, s := range specs {
		out = append(out, &Tool{s, ask})
	}
	return out
}

func (t *Tool) Name() string           { return t.spec.Name }
func (t *Tool) Description() string    { return t.spec.Description }
func (t *Tool) Schema() jsontext.Value { return t.spec.Schema }
func (t *Tool) Effect() log.Effect     { return t.spec.Effect }

// IsOutward says whether the tool reaches places outside.
func (t *Tool) IsOutward() bool { return t.spec.Outside }

// Run sends the call to the host. The loop has written it down before.
func (t *Tool) Run(ctx context.Context, call tool.Call) (tool.Result, error) {
	return t.send(ctx, MethodTool, call)
}

// Recover asks the host what became of a call.
func (t *Tool) Recover(ctx context.Context, call tool.Call) (tool.Result, error) {
	if !t.spec.Recover {
		return tool.Result{}, &tool.Unknown{Err: errors.New("the host cannot tell")}
	}
	return t.send(ctx, MethodOutcome, call)
}

func (t *Tool) send(ctx context.Context, m Method, call tool.Call) (tool.Result, error) {
	ctx, stop := context.WithTimeoutCause(ctx, time.Duration(t.spec.TimeoutSeconds)*time.Second, errors.New("the host did not answer in time"))
	defer stop()
	a, err := t.ask(ctx, Request{Method: m, Call: call.Name, Tool: t.spec.Name, Args: call.Args})
	result := tool.Result{Text: a.Text, Outside: t.spec.Outside}
	switch {
	case errors.Is(err, ErrNotSent) && m == MethodTool:
		return tool.Result{}, &tool.Failed{Text: "The program that has this tool cannot be reached. The call was not run."}
	case err != nil:
		return tool.Result{}, &tool.Unknown{Err: err}
	case a.Outcome == Done:
		return result, nil
	case a.Outcome == Failed:
		return result, &tool.Failed{Text: a.Text}
	}
	return tool.Result{}, &tool.Unknown{Err: errors.New("the host does not know the outcome")}
}
