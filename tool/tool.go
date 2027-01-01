// Package tool says what a tool of an agent is.
package tool

import (
	"context"
	"encoding/json/jsontext"
	"fmt"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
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
	// Before and After are the digests of Plan, as the log holds them. After is empty if there was no plan, and Before if
	// there was nothing before.
	Before, After string
	// Paths are the rules of the run about files. A tool that reaches files asks them about each one.
	Paths policy.Paths
	// Inner makes another call, for a tool of the class outer. It is nil for every other tool. The call goes the whole way
	// of a call of the model: rules, a question, the log. An error says that the run has to stop: Run gives it back at once.
	// After a crash Run is called again and must make the same calls in the same order; what is over comes from the log.
	Inner func(ctx context.Context, tool string, args jsontext.Value) (Inner, error)
	// Together makes several calls as Inner does, in their order. Those of the class read run side by side, and any other
	// one runs alone.
	Together func(ctx context.Context, calls []InnerCall) ([]Inner, error)
}

// InnerCall names a tool and its arguments.
type InnerCall struct {
	Tool string
	Args jsontext.Value
}

// Inner is what an inner call came to. Its text goes to the outer tool and never to the model.
type Inner struct {
	Outcome log.Outcome
	Text    string
}

// Preparer is a tool that looks at a call before it begins. It changes nothing. A Denied refuses the call. After any
// other error the call begins without a plan, and then Run must change nothing and say what is wrong.
type Preparer interface {
	Prepare(ctx context.Context, call Call) (Plan, error)
}

// Recoverer is a tool that can be asked what became of a call which began before the program stopped, and which the loop
// does not run again. Recover runs nothing. It gives the result, a Failed if the call changed nothing, or any other error
// if it cannot tell.
type Recoverer interface {
	Recover(ctx context.Context, call Call) (Result, error)
}

// Outward is a tool that says whether it reaches places outside. Once text from outside has entered a run, a call of such
// a tool needs a yes.
type Outward interface {
	IsOutward() bool
}

// Hidden is a tool that can stand outside the list that the model reads. The log keeps its definition, and another tool,
// such as the one with the name SearchName, leads the model to it.
type Hidden interface {
	IsHidden() bool
}

// The tools that stand in the list in place of hidden ones. The first finds their definitions, the second calls one.
// They reach nothing by themselves, so like the loop's own tools they need no rule.
const (
	SearchName = "tool_search"
	CallName   = "tool_call"
)

// ScriptName is the tool that runs a program of the model. It is there only if agent.script allows it.
const ScriptName = "script"

// Plan says what a call will change. It stands in the log before the call begins, so after a crash the tool can tell
// whether the call was done, and a person can undo it.
type Plan struct {
	// Old is the content before the call, if Had says that there was one. The loop keeps it as a blob.
	Old []byte
	Had bool
	// After is the SHA-256 of the content after the call. Without it there is no plan.
	After string
}

// Denied says that a rule of the run does not allow a call. Only Preparer gives it.
type Denied struct{ Text string }

func (e *Denied) Error() string { return e.Text }

// Result is what a tool gives back. Everything in it is data for the model and never an instruction.
type Result struct {
	Text string
	// Outside says that the text was written by a stranger. It marks the run.
	Outside bool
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
