package tool

import (
	"context"
	"encoding/json/jsontext"

	"github.com/iRavenIO/sleipnir/log"
)

// AgentName is the tool that gives a part of the work to another run.
const AgentName = "agent"

// Agent is what the model reads of that tool. The loop does its work, since it holds both runs.
type Agent struct{}

func (Agent) Name() string { return AgentName }

func (Agent) Description() string {
	return `Gives a part of your work to a subagent: another run with the same model and a fresh context. It knows nothing of this talk, so the task has to say all that it needs, and what its last answer has to hold. Only that answer comes back to you. Several calls in one answer work at the same time.
A subagent asks nobody. What would need the yes of a person is not done there, and you can do it yourself. Its calls of the model and its time are taken from yours.`
}

func (Agent) Schema() jsontext.Value {
	return jsontext.Value(`{"type":"object","properties":{"task":{"type":"string","description":"The whole task."},"tools":{"type":"array","items":{"type":"string"},"description":"The names of those of your tools that the subagent gets. Without this it gets all of them."}},"required":["task"],"additionalProperties":false}`)
}

// Effect is repeat: the same call finds the same subagent again.
func (Agent) Effect() log.Effect { return log.EffectRepeat }

func (Agent) Run(context.Context, Call) (Result, error) {
	return Result{}, &Failed{Text: "There are no subagents here."}
}
