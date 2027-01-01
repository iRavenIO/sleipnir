package policy

import (
	"net/url"
	"path"
	"slices"
	"strings"
)

// Decision is what becomes of a call.
type Decision string

const (
	Deny  Decision = "deny"
	Ask   Decision = "ask"
	Allow Decision = "allow"
)

// Rule gives what the policy says about a tool by its name: deny before ask before allow. named is false if no rule names
// the tool.
func (p *Policy) Rule(tool string) (d Decision, named bool) {
	server, isMCP := serverOf(tool)
	switch {
	case names(p.Tools.Deny, tool), isMCP && !slices.Contains(p.MCP.Allow, server):
		return Deny, true
	case names(p.Tools.Ask, tool):
		return Ask, true
	case names(p.Tools.Allow, tool):
		return Allow, true
	}
	return Deny, false
}

// Tool decides about a call. One that no rule names is asked when a person is there and denied when not.
func (p *Policy) Tool(tool string, person bool) Decision {
	d, named := p.Rule(tool)
	if !named && person {
		return Ask
	}
	return d
}

// AfterMark decides about an outward call once text from outside has entered the run.
func (p *Policy) AfterMark(person bool) Decision {
	switch p.Tainted {
	case Allow:
		return Allow
	case Ask, "":
		if person {
			return Ask
		}
	}
	return Deny
}

// MayFetch says whether agent.fetch.allow names the host and the path of an address. A host stands there with its port
// if the address has one.
func (p *Policy) MayFetch(u *url.URL) bool {
	at := path.Clean("/" + u.Path)
	for _, allowed := range p.Fetch.Allow {
		host, below, _ := strings.Cut(allowed, "/")
		below = path.Clean("/" + below)
		if host != "" && strings.EqualFold(host, u.Host) && (below == "/" || at == below || strings.HasPrefix(at, below+"/")) {
			return true
		}
	}
	return false
}

// MayUse says whether a run may ask a model.
func (p *Policy) MayUse(model string) bool { return slices.Contains(p.Model.Allow, model) }

// Reads says whether an MCP tool is taken as changing nothing.
func (p *Policy) Reads(tool string) bool { return slices.Contains(p.MCP.Read, tool) }

// Lower gives the lower one of each limit.
func (l Limits) Lower(turns, minutes, modelCalls int) (int, int, int) {
	return lower(l.Turns, turns), lower(l.Minutes, minutes), lower(l.ModelCalls, modelCalls)
}

func lower(policy, caller int) int {
	if policy == 0 {
		return caller
	}
	return min(policy, caller)
}

// serverOf gives the server of a tool that is named mcp__<server>__<tool>. What only looks like one has the server "",
// which no policy allows.
func serverOf(tool string) (server string, isMCP bool) {
	rest, isMCP := strings.CutPrefix(tool, "mcp__")
	if !isMCP {
		return "", false
	}
	server, name, _ := strings.Cut(rest, "__")
	if server == "" || name == "" {
		return "", true
	}
	return server, true
}

func names(list []string, tool string) bool {
	server, _ := serverOf(tool)
	return slices.Contains(list, tool) || server != "" && slices.Contains(list, "mcp__"+server+"__*")
}
