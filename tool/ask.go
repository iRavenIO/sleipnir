package tool

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/iRavenIO/sleipnir/log"
)

// AskName is the name of Ask. No other tool of a run can have it.
const AskName = "ask"

// Toucher is a tool that can say in one sentence what a call will touch, such as "It sends a letter to Ada." The person
// reads it before the answer. Without it the sentence names only the tool and its class.
type Toucher interface {
	Touches(args jsontext.Value) string
}

// Ask lets the model ask the person a question of content. It gives no permission for anything.
type Ask struct {
	// Answer gives the answer to the question of a call, which the loop has asked before the call began.
	Answer func(call Call) (string, error)
}

func (Ask) Name() string { return AskName }

func (Ask) Description() string {
	return "Asks the person one question and waits for the answer. Use it only when the work cannot go on without it. " +
		"It is no way to get a permission: for a call that needs one the person is asked anyway."
}

func (Ask) Schema() jsontext.Value {
	return jsontext.Value(`{"type":"object","properties":{"question":{"type":"string"}},"required":["question"],"additionalProperties":false}`)
}

func (Ask) Effect() log.Effect { return log.EffectRead }

// Question reads the question from the arguments of a call.
func (Ask) Question(args jsontext.Value) (string, error) {
	var v struct {
		Question string `json:"question"`
	}
	if err := json.Unmarshal(args, &v, json.RejectUnknownMembers(true)); err != nil {
		return "", &Failed{fmt.Sprintf("The arguments do not fit the schema: %v", err)}
	}
	if strings.TrimSpace(v.Question) == "" {
		return "", &Failed{"The question is empty."}
	}
	return v.Question, nil
}

func (a Ask) Run(_ context.Context, call Call) (Result, error) {
	if _, err := a.Question(call.Args); err != nil {
		return Result{}, err
	}
	text, err := a.Answer(call)
	return Result{Text: text}, err
}
