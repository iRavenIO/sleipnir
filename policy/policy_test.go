package policy

import (
	"net/url"
	"testing"
	"time"
)

func TestTheZeroValueOpensNothing(t *testing.T) {
	var p Policy
	for _, tool := range []string{"send", "mcp__mail__send", "mcp__", "mcp____", "mcp__mail__*", ""} {
		if p.Tool(tool, true) == Allow || p.Tool(tool, false) != Deny {
			t.Errorf("%q: %s, and %s without a person", tool, p.Tool(tool, true), p.Tool(tool, false))
		}
	}
	u, _ := url.Parse("https://example.org/")
	if p.MayUse("small") || p.MayFetch(u) || p.Reads("mcp__mail__list") || p.AfterMark(true) != Ask || p.AfterMark(false) != Deny {
		t.Error("it opens something")
	}
	if p.Limits.Inner() != 200 || (Limits{InnerCalls: 3}).Inner() != 3 {
		t.Error("agent.limits.inner_calls")
	}
	if p.Questions.Timeout() != time.Hour || p.Questions.Most() != 20 {
		t.Errorf("%v and %d", p.Questions.Timeout(), p.Questions.Most())
	}
	if a, b, c := p.Limits.Lower(1, 2, 3); a != 1 || b != 2 || c != 3 {
		t.Errorf("the limits of the caller became %d, %d, %d", a, b, c)
	}
}

func TestTools(t *testing.T) {
	p := Policy{
		Tools: Tools{
			Deny:  []string{"a", "mcp__bad__*", "mcp__mail__wipe"},
			Ask:   []string{"a", "b", "mcp__mail__send"},
			Allow: []string{"a", "b", "c", "mcp__mail__*", "mcp__bad__*", "mcp__other__x", "d*"},
		},
		MCP: MCP{Allow: []string{"mail", "bad", "quiet"}},
	}
	for tool, want := range map[string][2]Decision{ // with a person and without
		"a": {Deny, Deny}, "b": {Ask, Ask}, "c": {Allow, Allow}, "unknown": {Ask, Deny},
		"dd":              {Ask, Deny}, // only the tools of a server can be named by a pattern
		"mcp__mail__list": {Allow, Allow}, "mcp__mail__send": {Ask, Ask}, "mcp__mail__wipe": {Deny, Deny},
		"mcp__mail2__list": {Deny, Deny}, "mcp__bad__x": {Deny, Deny}, "mcp__quiet__x": {Ask, Deny},
		"mcp__other__x": {Deny, Deny}, // its server is not allowed
		"mcp__mail__":   {Deny, Deny}, "mcp__mail": {Deny, Deny},
	} {
		if got := [2]Decision{p.Tool(tool, true), p.Tool(tool, false)}; got != want {
			t.Errorf("%s: %v, want %v", tool, got, want)
		}
	}
}

func TestFetch(t *testing.T) {
	p := Policy{Fetch: Fetch{Allow: []string{"example.org/docs", "Open.example", "local.example:8080/", "", "/x"}}}
	for address, want := range map[string]bool{
		"https://example.org/docs": true, "https://example.org/docs/a?b=c": true, "https://EXAMPLE.org/docs/": true,
		"https://example.org/docs2": false, "https://example.org/": false, "https://example.org/docs/../x": false,
		"https://example.org/docs/..%2fx": false, "https://example.org.evil.example/docs": false, "https://example.org@evil.example/docs": false,
		"https://open.example": true, "https://open.example/any": true, "https://open.example:81/": false, "https://sub.open.example/": false,
		"http://local.example:8080/x": true, "http://local.example/x": false, "file:///x": false,
	} {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		if p.MayFetch(u) != want {
			t.Errorf("%s: %v", address, !want)
		}
	}
}

func TestTheOtherKeys(t *testing.T) {
	p := Policy{
		MCP: MCP{Read: []string{"mcp__mail__list", "mcp__mail__*"}}, Model: Model{Allow: []string{"small"}},
		Limits: Limits{Turns: 5, Minutes: 50}, Questions: Questions{TimeoutMinutes: 2, Max: 3},
	}
	if !p.Reads("mcp__mail__list") || p.Reads("mcp__mail__send") {
		t.Error("agent.mcp.read")
	}
	if !p.MayUse("small") || p.MayUse("smaller") || p.MayUse("") {
		t.Error("agent.model.allow")
	}
	if a, b, c := p.Limits.Lower(10, 20, 30); a != 5 || b != 20 || c != 30 {
		t.Errorf("agent.limits: %d, %d, %d", a, b, c)
	}
	if p.Questions.Timeout() != 2*time.Minute || p.Questions.Most() != 3 {
		t.Error("agent.ask")
	}
	for tainted, want := range map[Decision][2]Decision{Deny: {Deny, Deny}, Ask: {Ask, Deny}, Allow: {Allow, Allow}, "alow": {Deny, Deny}} {
		p.Tainted = tainted
		if got := [2]Decision{p.AfterMark(true), p.AfterMark(false)}; got != want {
			t.Errorf("agent.tainted %s: %v", tainted, got)
		}
	}
}

// A lower number is the stricter one, and nothing allows more than the most.
func TestSubagents(t *testing.T) {
	for _, c := range []struct {
		s           Subagents
		depth, most int
	}{{Subagents{}, 1, 4}, {Subagents{1, 1}, 1, 1}, {Subagents{2, 3}, 2, 3}, {Subagents{9, 9}, 2, 4}} {
		if c.s.Deepest() != c.depth || c.s.Most() != c.most {
			t.Errorf("%+v gives %d and %d", c.s, c.s.Deepest(), c.s.Most())
		}
	}
}
