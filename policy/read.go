package policy

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
)

// Read reads a policy from JSON. Its members have the names of the keys: agent.tools.deny is {"agent":{"tools":
// {"deny":[]}}}. An unknown member is refused, because it may be a rule with a mistake in its name.
func Read(text []byte) (Policy, error) {
	var v struct {
		Agent struct {
			Tools struct {
				Deny  []string `json:"deny"`
				Ask   []string `json:"ask"`
				Allow []string `json:"allow"`
			} `json:"tools"`
			Fetch struct {
				Allow []string `json:"allow"`
			} `json:"fetch"`
			MCP struct {
				Allow []string `json:"allow"`
				Read  []string `json:"read"`
			} `json:"mcp"`
			Paths struct {
				Deny     []string `json:"deny"`
				ReadOnly []string `json:"readonly"`
				Stranger []string `json:"stranger"`
			} `json:"paths"`
			Model struct {
				Allow []string `json:"allow"`
			} `json:"model"`
			Limits struct {
				Turns      int `json:"turns"`
				Minutes    int `json:"minutes"`
				ModelCalls int `json:"model_calls"`
				InnerCalls int `json:"inner_calls"`
			} `json:"limits"`
			Ask struct {
				TimeoutMinutes int `json:"timeout_minutes"`
				Max            int `json:"max"`
			} `json:"ask"`
			Subagents struct {
				Depth int `json:"depth"`
				Max   int `json:"max"`
			} `json:"subagents"`
			Tainted Decision `json:"tainted"`
			Script  bool     `json:"script"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(text, &v, json.RejectUnknownMembers(true)); err != nil {
		return Policy{}, err
	}
	a := v.Agent
	for _, n := range []int{a.Limits.Turns, a.Limits.Minutes, a.Limits.ModelCalls, a.Limits.InnerCalls, a.Ask.TimeoutMinutes, a.Ask.Max, a.Subagents.Depth, a.Subagents.Max} {
		if n < 0 {
			return Policy{}, errors.New("a number is under 0")
		}
	}
	if a.Subagents.Depth > MostDepth || a.Subagents.Max > MostSubagents {
		return Policy{}, fmt.Errorf("agent.subagents.depth is at most %d, and agent.subagents.max at most %d", MostDepth, MostSubagents)
	}
	if !slices.Contains([]Decision{"", Deny, Ask, Allow}, a.Tainted) {
		return Policy{}, errors.New("agent.tainted is deny, ask or allow")
	}
	return Policy{
		Tools:     Tools(a.Tools),
		Fetch:     Fetch(a.Fetch),
		MCP:       MCP(a.MCP),
		Paths:     Paths(a.Paths),
		Model:     Model(a.Model),
		Limits:    Limits(a.Limits),
		Questions: Questions(a.Ask),
		Subagents: Subagents(a.Subagents),
		Tainted:   a.Tainted,
		Script:    a.Script,
	}, nil
}
