package door

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/iRavenIO/sleipnir/log"
)

// Chat is the door openai_chat. The names of its fields are those of the provider's reference:
// https://developers.openai.com/api/reference/resources/chat
//
// The reference knows no reasoning in an answer, so none is kept and none is sent back.
type Chat struct{ caller }

// NewChat gives the door at base, to which it adds /v1/chat/completions.
func NewChat(base, key string) *Chat {
	return &Chat{newCaller(base, "/v1/chat/completions", bearer(key))}
}

// chatStops maps each finish_reason of the reference but function_call. That one ends an answer in an older form, whose
// call this door does not read.
var chatStops = map[string]log.Stop{
	"stop":           log.StopDone,
	"tool_calls":     log.StopTools,
	"length":         log.StopLength,
	"content_filter": log.StopRefused,
}

type chatFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Parameters  jsontext.Value `json:"parameters"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatCalled struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatCall struct {
	ID       string     `json:"id"`
	Type     string     `json:"type"`
	Function chatCalled `json:"function"`
}

type chatPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatMessage struct {
	Role string `json:"role"`
	// Content is a string, and for the user always a list of parts, which can grow without another form.
	Content    any        `json:"content,omitzero"`
	ToolCalls  []chatCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitzero"`
}

type chatStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatFormat struct {
	Type   string     `json:"type"`
	Schema chatSchema `json:"json_schema"`
}

type chatSchema struct {
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema jsontext.Value `json:"schema"`
}

type chatRequest struct {
	Model         string            `json:"model"`
	MaxTokens     int               `json:"max_completion_tokens"`
	Stream        bool              `json:"stream"`
	StreamOptions chatStreamOptions `json:"stream_options"`
	Store         bool              `json:"store"`
	Tools         []chatTool        `json:"tools,omitempty"`
	Format        *chatFormat       `json:"response_format,omitempty"`
	Messages      []chatMessage     `json:"messages"`
}

func chatBody(req *Request, opt Options) ([]byte, error) {
	if err := sendable(req, opt); err != nil {
		return nil, err
	}
	out := chatRequest{Model: opt.Model, MaxTokens: opt.MaxTokens, Stream: true, StreamOptions: chatStreamOptions{IncludeUsage: true}}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, chatTool{"function", chatFunction{t.Name, t.Description, t.Schema}})
	}
	if len(req.Form) > 0 {
		out.Format = &chatFormat{jsonSchema, chatSchema{formName, true, req.Form}}
	}
	if s := system(req); s != "" {
		out.Messages = append(out.Messages, chatMessage{Role: "system", Content: s})
	}
	for i, m := range req.Messages {
		var asked []chatPart
		var said *chatMessage // the message of the answer that is being written
		var of uint64
		// Each answer is a message of its own, so a later one never changes what was sent.
		answer := func(b Block) *chatMessage {
			if said == nil || of != b.Answer {
				out.Messages = append(out.Messages, chatMessage{Role: "assistant"})
				said, of = &out.Messages[len(out.Messages)-1], b.Answer
			}
			return said
		}
		for _, b := range m.Blocks {
			switch {
			case b.Type == BlockText && m.Role == RoleUser:
				asked = append(asked, chatPart{"text", b.Text})
			case b.Type == BlockText:
				if msg := answer(b); msg.Content == nil {
					msg.Content = b.Text
				} else {
					return nil, fmt.Errorf("%w: message %d holds an answer with two texts", ErrRequest, i)
				}
			case b.Type == BlockToolCall:
				msg := answer(b)
				msg.ToolCalls = append(msg.ToolCalls, chatCall{b.Call, "function", chatCalled{b.Tool, object(b.Args)}})
			case b.Type == BlockToolResult:
				// The results of a message stand before its texts, so they also come first here.
				out.Messages = append(out.Messages, chatMessage{Role: "tool", ToolCallID: b.Call, Content: resultText(b)})
			default:
				return nil, unknownBlock(i, b)
			}
		}
		if len(asked) > 0 {
			out.Messages = append(out.Messages, chatMessage{Role: "user", Content: asked})
		}
	}
	return marshalBody(out)
}

// Call sends the request as a stream.
func (d *Chat) Call(ctx context.Context, req *Request, opt Options, emit func(Event)) (*Answer, error) {
	body, err := chatBody(req, opt)
	if err != nil {
		return nil, err
	}
	return d.post(ctx, body, opt, &chatAnswer{emit: emit})
}

type chatAnswer struct {
	emit    func(Event)
	text    strings.Builder
	calls   []*chatOpenCall
	reason  string
	refused bool
	usage   openAIUsage
}

type chatOpenCall struct {
	id, name string
	args     strings.Builder
}

type chatChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content   string `json:"content"`
			Refusal   string `json:"refusal"`
			ToolCalls []struct {
				Index    int        `json:"index"`
				ID       string     `json:"id"`
				Function chatCalled `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
	Error *wireError   `json:"error"`
}

func (a *chatAnswer) event(data []byte) (done bool, err error) {
	if string(bytes.TrimSpace(data)) == "[DONE]" {
		return true, nil
	}
	var c chatChunk
	if err := json.Unmarshal(data, &c); err != nil {
		return false, fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	if c.Error != nil {
		return false, c.Error.refusal()
	}
	if c.Usage != nil {
		a.usage = *c.Usage
	}
	for _, choice := range c.Choices {
		if choice.Index != 0 {
			return false, fmt.Errorf("%w: it has a second choice, and only one was asked for", ErrAnswer)
		}
		d := &choice.Delta
		if a.reason != "" && (d.Content != "" || d.Refusal != "" || len(d.ToolCalls) > 0) {
			return false, fmt.Errorf("%w: it goes on after the finish_reason", ErrAnswer)
		}
		a.text.WriteString(d.Content)
		a.text.WriteString(d.Refusal)
		a.refused = a.refused || d.Refusal != ""
		tell(a.emit, Event{Type: BlockText, Text: d.Content + d.Refusal})
		for _, part := range d.ToolCalls {
			switch {
			case part.Index == len(a.calls):
				if part.ID == "" || part.Function.Name == "" {
					return false, fmt.Errorf("%w: a tool call has no id or no name", ErrAnswer)
				}
				a.calls = append(a.calls, &chatOpenCall{id: part.ID, name: part.Function.Name})
				tell(a.emit, Event{Type: BlockToolCall, Call: part.ID, Tool: part.Function.Name})
			case part.Index < 0 || part.Index > len(a.calls):
				return false, fmt.Errorf("%w: tool call %d begins in the wrong place", ErrAnswer, part.Index)
			case part.ID != "" && part.ID != a.calls[part.Index].id,
				part.Function.Name != "" && part.Function.Name != a.calls[part.Index].name:
				return false, fmt.Errorf("%w: tool call %d has two ids or two names", ErrAnswer, part.Index)
			}
			a.calls[part.Index].args.WriteString(part.Function.Arguments)
		}
		if r := choice.FinishReason; r != "" {
			if a.reason != "" && a.reason != r {
				return false, fmt.Errorf("%w: it has two finish_reasons", ErrAnswer)
			}
			a.reason = r
		}
	}
	return false, nil
}

func (a *chatAnswer) finish() (*Answer, error) {
	if a.reason == "" {
		return nil, fmt.Errorf("%w: it has no finish_reason", ErrAnswer)
	}
	usage, err := a.usage.neutral()
	if err != nil {
		return nil, err
	}
	var blocks []log.Block
	if a.text.Len() > 0 {
		blocks = append(blocks, log.Block{Type: log.BlockText, Text: a.text.String()})
	}
	for _, c := range a.calls {
		args := c.args.String()
		if args == "" {
			args = "{}" // a tool that takes nothing
		}
		blocks = append(blocks, log.Block{Type: log.BlockToolCall, Call: c.id, Tool: c.name, Args: args})
	}
	stop, known := chatStops[a.reason]
	if a.refused && known {
		stop = log.StopRefused
	}
	return &Answer{Blocks: blocks, Stop: settle(stop, known, blocks), Usage: usage}, nil
}
