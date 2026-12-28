// Package fake holds a scripted model for tests that need no HTTP.
package fake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
)

// ErrEmpty says that the script has no answer left.
var ErrEmpty = errors.New("fake: the script has no answer left")

// Step is what one call gets: the answer or the error.
type Step struct {
	Answer *door.Answer
	Err    error
}

// Call is a call that came in. The request is a copy.
type Call struct {
	Request door.Request
	Options door.Options
}

// Model is a door that gives its steps in order and keeps each call. It may be used from several goroutines.
type Model struct {
	mu    sync.Mutex
	steps []Step
	next  func(req *door.Request) Step
	calls []Call
}

// New gives a model with a script.
func New(steps ...Step) *Model { return &Model{steps: steps} }

// NewFunc gives a model that finds its answer in the request alone. It answers the same request in the same way, also
// after a crash.
func NewFunc(next func(req *door.Request) Step) *Model { return &Model{next: next} }

// Call gives the next step. Like a real door it refuses a request with open calls.
func (m *Model) Call(ctx context.Context, req *door.Request, opt door.Options, emit func(door.Event)) (*door.Answer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Open > 0 {
		return nil, fmt.Errorf("%w: %d tool calls have no result", door.ErrRequest, req.Open)
	}
	m.mu.Lock()
	m.calls = append(m.calls, Call{Request: clone(req), Options: opt})
	var step Step
	switch {
	case m.next != nil:
		step = m.next(req)
	case len(m.steps) == 0:
		step.Err = ErrEmpty
	default:
		step, m.steps = m.steps[0], m.steps[1:]
	}
	m.mu.Unlock()

	if step.Err != nil {
		return nil, step.Err
	}
	if step.Answer == nil {
		return nil, errors.New("fake: a step has neither an answer nor an error")
	}
	if emit != nil {
		for _, b := range step.Answer.Blocks {
			switch b.Type {
			case log.BlockText:
				emit(door.Event{Type: door.BlockText, Text: b.Text})
			case log.BlockToolCall:
				emit(door.Event{Type: door.BlockToolCall, Call: b.Call, Tool: b.Tool})
			}
		}
	}
	answer := *step.Answer
	answer.Blocks = slices.Clone(answer.Blocks)
	return &answer, nil
}

// Calls gives the calls so far, in their order.
func (m *Model) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

func clone(req *door.Request) door.Request {
	out := *req
	out.Tools = slices.Clone(req.Tools)
	out.System2 = slices.Clone(req.System2)
	out.Marks = slices.Clone(req.Marks)
	out.Messages = slices.Clone(req.Messages)
	for i := range out.Messages {
		out.Messages[i].Blocks = slices.Clone(out.Messages[i].Blocks)
	}
	return out
}
