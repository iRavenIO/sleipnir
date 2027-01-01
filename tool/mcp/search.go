package mcp

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

const (
	maxFound      = 10
	maxFoundBytes = 12 << 10 // so the result stands whole in the request
	maxNames      = 150
)

// search finds definitions by words. It reads only what the log holds, and reaches no server.
type search struct{ tools []*Tool }

func (*search) Name() string { return tool.SearchName }

func (s *search) Description() string {
	return fmt.Sprintf("Finds tools by words. There are %d tools from outside servers that are not in your list. The result holds the names, the descriptions and the schemas of those that fit best. Call one of them with %s.", len(s.tools), tool.CallName)
}

func (*search) Schema() jsontext.Value {
	return jsontext.Value(`{"type":"object","properties":{"words":{"type":"string","description":"Words that the name or the description of the tool may hold."}},"required":["words"],"additionalProperties":false}`)
}

func (*search) Effect() log.Effect { return log.EffectRead }

func (s *search) Run(_ context.Context, call tool.Call) (tool.Result, error) {
	var args struct {
		Words string `json:"words"`
	}
	if err := json.Unmarshal(call.Args, &args); err != nil || strings.TrimSpace(args.Words) == "" {
		return tool.Result{}, &tool.Failed{Text: "The argument words is missing."}
	}
	type hit struct {
		*Tool
		score int
	}
	var hits []hit
	for _, t := range s.tools {
		name, about, score := strings.ToLower(t.Name()), strings.ToLower(t.Description()), 0
		for _, w := range strings.Fields(strings.ToLower(args.Words)) {
			switch {
			case strings.Contains(name, w):
				score += 3
			case strings.Contains(about, w):
				score++
			}
		}
		if score > 0 {
			hits = append(hits, hit{t, score})
		}
	}
	if len(hits) == 0 {
		names := []string{}
		for _, t := range s.tools[:min(len(s.tools), maxNames)] {
			names = append(names, t.Name())
		}
		text := "No tool has one of these words. These are the names: " + strings.Join(names, ", ")
		if more := len(s.tools) - len(names); more > 0 {
			text += fmt.Sprintf(", and %d more", more)
		}
		return tool.Result{Text: text + "."}, nil
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return cmp.Compare(b.score, a.score) })
	out, size := []string{}, 0
	for _, h := range hits[:min(len(hits), maxFound)] {
		line, err := json.Marshal(h.definition)
		if err != nil {
			return tool.Result{}, err
		}
		if size += len(line); size > maxFoundBytes && len(out) > 0 {
			break
		}
		out = append(out, string(line))
	}
	head := fmt.Sprintf("%d tools have one of these words. The best %d, as their servers describe them:", len(hits), len(out))
	return tool.Result{Text: head + "\n" + strings.Join(out, "\n")}, nil
}

// caller calls a tool by its name. It is an outer call, so the call that it makes has its own rules, its own question
// and its own place in the log.
type caller struct{ tools []*Tool }

func (*caller) Name() string { return tool.CallName }

func (*caller) Description() string {
	return "Calls a tool that " + tool.SearchName + " has found, by its whole name and with the arguments that its schema wants."
}

func (*caller) Schema() jsontext.Value {
	return jsontext.Value(`{"type":"object","properties":{"name":{"type":"string","description":"The whole name of the tool."},"arguments":{"type":"object","description":"The arguments of the tool."}},"required":["name","arguments"],"additionalProperties":false}`)
}

func (*caller) Effect() log.Effect { return log.EffectOuter }

func (c *caller) Run(ctx context.Context, call tool.Call) (tool.Result, error) {
	var args struct {
		Name      string         `json:"name"`
		Arguments jsontext.Value `json:"arguments"`
	}
	if err := json.Unmarshal(call.Args, &args); err != nil || args.Arguments.Kind() != '{' {
		return tool.Result{}, &tool.Failed{Text: "The arguments are name and arguments, and arguments is an object."}
	}
	if !slices.ContainsFunc(c.tools, func(t *Tool) bool { return t.Name() == args.Name }) {
		return tool.Result{}, &tool.Failed{Text: fmt.Sprintf("There is no tool with the name %.80q here. Look for it with %s.", args.Name, tool.SearchName)}
	}
	got, err := call.Inner(ctx, args.Name, args.Arguments)
	switch {
	case err != nil:
		return tool.Result{}, err
	case got.Outcome == log.OutcomeOK:
		return tool.Result{Text: got.Text}, nil
	case got.Outcome == log.OutcomeUnknown:
		return tool.Result{}, &tool.Unknown{Err: errors.New("the outcome of the inner call is not known")}
	}
	return tool.Result{}, &tool.Failed{Text: got.Text}
}
