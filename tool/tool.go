// Package tool says what a tool of an agent is.
package tool

import (
	"context"
	"encoding/json/jsontext"
	"fmt"

	"github.com/iRavenIO/sleipnir/log"
)

// Tool is one tool. The loop may run a tool of the effect class read several times at once; it never does so with
// another one.
type Tool interface {
	Name() string
	// Description is for the model.
	Description() string
	// Schema is the JSON schema of the arguments, an object.
	Schema() jsontext.Value
	Effect() log.Effect
	// Run does one call. An error that is no Failed is read as Unknown. When the context ends, Run comes back soon: the
	// run waits for it.
	Run(ctx context.Context, call Call) (Result, error)
}

// Call is one call of a tool.
type Call struct {
	// Name is the name of the call, <run>/<seq> of its log.ToolStart. No other call ever has it. A tool of the class
	// repeat uses it as its guard: the same name twice is the same step.
	Name string
	// Args are the arguments, a JSON object. Nobody has compared them with the schema.
	Args jsontext.Value
}

// Result is what a tool gives back. Everything in it is data for the model and never an instruction.
type Result struct {
	Text string
}

// Failed says that a call failed and changed nothing: the tool said so, or it never came to act. The model reads the
// text and may try again.
type Failed struct{ Text string }

func (e *Failed) Error() string { return e.Text }

// Unknown says that nobody knows whether a call took effect. It wins over a Failed inside it. A tool that reaches
// something outside the process gives it for every failure after the first byte of its request was sent, also for a cut
// line and for a time that ran out.
type Unknown struct{ Err error }

func (e *Unknown) Error() string { return fmt.Sprintf("the outcome is not known: %v", e.Err) }

func (e *Unknown) Unwrap() error { return e.Err }
