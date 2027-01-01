// Package policy says what an agent may do. It decides about names and numbers alone and never about the text of an
// argument, because a model can write the same thing in many ways.
package policy

import "time"

// The questions of a run whose policy names no numbers.
const (
	defaultTimeout = 60
	defaultMax     = 20
	defaultInner   = 200

	defaultDepth = 1
	// MostDepth and MostSubagents are the most that agent.subagents can allow.
	MostDepth     = 2
	MostSubagents = 4
)

// Policy is what holds for one run. The caller gives it merged and checked. The zero value is the strict one: it allows
// no model, and no tool without a question.
type Policy struct {
	Tools     Tools
	Fetch     Fetch
	MCP       MCP
	Paths     Paths
	Model     Model
	Limits    Limits
	Questions Questions
	Subagents Subagents
	Script    bool     // agent.script: whether the model may run a program that calls the tools. false is the stricter value
	Tainted   Decision // agent.tainted: what becomes of outward calls once text from outside has entered the run. Empty is Ask
}

// Tools holds names of tools. mcp__<server>__* names all tools of one server.
type Tools struct {
	Deny  []string // agent.tools.deny
	Ask   []string // agent.tools.ask
	Allow []string // agent.tools.allow
}

// Fetch holds what the tool fetch may read.
type Fetch struct {
	// Allow is agent.fetch.allow: hosts, each with a path or without one, such as example.org/docs. A path holds for
	// itself and for all below it.
	Allow []string
}

// MCP holds what a run may do with servers of the Model Context Protocol.
type MCP struct {
	Allow []string // agent.mcp.allow: names of servers. A tool of any other server is denied
	Read  []string // agent.mcp.read: whole names of tools that are taken as changing nothing
}

// Model holds the models that a run may ask.
type Model struct {
	Allow []string // agent.model.allow
}

// Limits are agent.limits. A limit of 0 is none, and then that of the caller holds.
type Limits struct {
	Turns      int
	Minutes    int
	ModelCalls int
	InnerCalls int // agent.limits.inner_calls: how many calls one call can make. 0 is 200
}

// Inner is how many calls one call can make.
func (l Limits) Inner() int {
	if l.InnerCalls == 0 {
		return defaultInner
	}
	return l.InnerCalls
}

// Subagents are agent.subagents. In both the lower number is the stricter one.
type Subagents struct {
	Depth int // agent.subagents.depth: 1 lets a run have subagents, and 2 lets those have some too. 0 is 1
	Max   int // agent.subagents.max: how many work at once below one run. 0 is 4
}

// Deepest is how many runs can stand below each other under the first one.
func (s Subagents) Deepest() int {
	if s.Depth == 0 {
		return defaultDepth
	}
	return min(s.Depth, MostDepth)
}

// Most is how many subagents work at once.
func (s Subagents) Most() int {
	if s.Max == 0 {
		return MostSubagents
	}
	return min(s.Max, MostSubagents)
}

// Questions says how a run may ask the person.
type Questions struct {
	TimeoutMinutes int // agent.ask.timeout_minutes: after it the answer is no. 0 is 60
	Max            int // agent.ask.max: how many questions a run has. 0 is 20
}

// Timeout is how long a question waits for its answer.
func (q Questions) Timeout() time.Duration {
	if q.TimeoutMinutes == 0 {
		return defaultTimeout * time.Minute
	}
	return time.Duration(q.TimeoutMinutes) * time.Minute
}

// Most is how many questions a run may ask.
func (q Questions) Most() int {
	if q.Max == 0 {
		return defaultMax
	}
	return q.Max
}
