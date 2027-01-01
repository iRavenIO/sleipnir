package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/tool/host"
)

// parent asks the program that started this one. Each request is a line of the output, and the answer is a line of the
// input with the same id.
type parent struct {
	show *show

	mu    sync.Mutex
	gone  bool
	last  int
	waits map[string]waiting
}

// waiting is a request without an answer. The channel is closed when none can come.
type waiting struct {
	method host.Method
	answer chan host.Answer
}

// The methods beside those of the tools: the points of the loop.
const (
	beforeTool = "before_tool"
	afterTool  = "after_tool"
	beforeEnd  = "before_end"
)

// answers are the outcomes that an answer to a method can have.
var answers = map[host.Method][]host.Outcome{
	host.MethodTool:    {host.Done, host.Failed, host.Unknown},
	host.MethodOutcome: {host.Done, host.Failed, host.Unknown},
	beforeTool:         {"go", "ask", "deny"},
	afterTool:          {"keep", "replace"},
	beforeEnd:          {"end", "go_on"},
}

func (p *parent) ask(ctx context.Context, r host.Request) (host.Answer, error) {
	return p.send(ctx, request{Request: r})
}

// request is what the parent reads. Only the points give it an outcome or a text.
type request struct {
	host.Request
	Outcome log.Outcome `json:"outcome,omitzero"`
	Text    *string     `json:"text,omitzero"`
}

// send writes a request and waits for its answer.
func (p *parent) send(ctx context.Context, r request) (host.Answer, error) {
	p.mu.Lock()
	if p.gone {
		p.mu.Unlock()
		return host.Answer{}, host.ErrNotSent
	}
	p.last++
	id, answer := fmt.Sprintf("h%d", p.last), make(chan host.Answer, 1)
	if p.waits == nil {
		p.waits = map[string]waiting{}
	}
	p.waits[id] = waiting{r.Method, answer}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.waits, id)
	}()

	p.show.line(struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		request
	}{"host", id, r})
	select {
	case a, ok := <-answer:
		if !ok {
			return a, errors.New("the answer was lost")
		}
		return a, nil
	case <-ctx.Done():
		return host.Answer{}, context.Cause(ctx)
	}
}

func (p *parent) answer(id string, a host.Answer) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, ok := p.waits[id]
	if !ok {
		return fmt.Errorf("no call waits for the host answer %.80q", id)
	}
	delete(p.waits, id)
	if can := answers[w.method]; !slices.Contains(can, a.Outcome) {
		close(w.answer)
		return fmt.Errorf("the outcome of an answer to %s is one of %q", w.method, can)
	}
	if a.Outcome == "go_on" && strings.TrimSpace(a.Text) == "" {
		close(w.answer)
		return errors.New("go_on needs a text for the model")
	}
	w.answer <- a
	return nil
}

// lose ends the wait of every request: one of their answers may have been in a line that nobody can read, or the input
// has ended.
func (p *parent) lose(gone bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gone = p.gone || gone
	for id, w := range p.waits {
		close(w.answer)
		delete(p.waits, id)
	}
}

// points gives the points that the parent serves.
func (p *parent) points(names []string) (out loop.Points) {
	for _, name := range names {
		switch name {
		case beforeTool:
			out.BeforeTool = pointsOf{p}
		case afterTool:
			out.AfterTool = pointsOf{p}
		case beforeEnd:
			out.BeforeEnd = pointsOf{p}
		}
	}
	return out
}

type pointsOf struct{ p *parent }

func (o pointsOf) BeforeTool(ctx context.Context, tool string, args jsontext.Value) (loop.Say, string, error) {
	a, err := o.p.send(ctx, request{Request: host.Request{Method: beforeTool, Tool: tool, Args: args}})
	return loop.Say(a.Outcome), a.Text, err
}

func (o pointsOf) AfterTool(ctx context.Context, r loop.PointResult) (string, bool, error) {
	text := strings.ToValidUTF8(r.Text, "\ufffd")
	a, err := o.p.send(ctx, request{host.Request{Method: afterTool, Call: r.Call, Tool: r.Tool, Args: r.Args}, r.Outcome, &text})
	return a.Text, a.Outcome == "replace", err
}

func (o pointsOf) BeforeEnd(ctx context.Context, answer string) (string, error) {
	a, err := o.p.send(ctx, request{Request: host.Request{Method: beforeEnd}, Text: &answer})
	if a.Outcome != "go_on" {
		return "", err
	}
	return a.Text, err
}
