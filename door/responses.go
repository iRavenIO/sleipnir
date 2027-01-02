package door

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	"github.com/iRavenIO/sleipnir/log"
)

// Responses is the door openai_responses. The names of its fields are those of the provider's documents:
//
//   - https://developers.openai.com/api/docs/guides/function-calling
//   - https://developers.openai.com/api/docs/guides/reasoning
//   - https://developers.openai.com/api/docs/guides/keep-prefix-unchanged
//   - https://developers.openai.com/api/reference/resources/responses/streaming-events
//
// Nothing of a run rests at the provider: every request says store: false and holds the whole conversation. Each item of
// an answer goes back as it came, because it has members that the neutral form does not know, such as phase.
type Responses struct{ caller }

// NewResponses gives the door at base, to which it adds /v1/responses.
func NewResponses(base, key string) *Responses {
	return &Responses{newCaller(base, "/v1/responses", bearer(key))}
}

func bearer(key string) func(http.Header) {
	return func(h http.Header) { h.Set("authorization", "Bearer "+key) }
}

// responsesStops maps the reasons in incomplete_details that a request of this door can meet. The others belong to
// features that it does not use, so they are unknown here.
var responsesStops = map[string]log.Stop{
	"max_output_tokens":           log.StopLength,
	"reasoning_deadline_exceeded": log.StopLength,
	"content_filter":              log.StopRefused,
}

type responsesTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Parameters  jsontext.Value `json:"parameters"`
	// Strict is always sent, since a schema that was not written for it would be refused.
	Strict bool `json:"strict"`
}

type responsesMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responsesCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type responsesResult struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

type responsesText struct {
	Format responsesFormat `json:"format"`
}

type responsesFormat struct {
	Type   string         `json:"type"`
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema jsontext.Value `json:"schema"`
}

type responsesRequest struct {
	Model           string          `json:"model"`
	MaxOutputTokens int             `json:"max_output_tokens"`
	Stream          bool            `json:"stream"`
	Store           bool            `json:"store"`
	Tools           []responsesTool `json:"tools,omitempty"`
	Text            *responsesText  `json:"text,omitempty"`
	Input           []any           `json:"input"`
}

func responsesBody(req *Request, opt Options) ([]byte, error) {
	if err := sendable(req, opt); err != nil {
		return nil, err
	}
	out := responsesRequest{Model: opt.Model, MaxOutputTokens: opt.MaxTokens, Stream: true}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, responsesTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: t.Schema})
	}
	if len(req.Form) > 0 {
		out.Text = &responsesText{responsesFormat{jsonSchema, formName, true, req.Form}}
	}
	// The system text is the first item and not the member instructions, which newer models read behind the input.
	if s := system(req); s != "" {
		out.Input = append(out.Input, responsesMessage{"developer", s})
	}
	for i, m := range req.Messages {
		idle := idleThinking(m.Blocks)
		for j, b := range m.Blocks {
			switch b.Type {
			case BlockText:
				if len(b.Opaque) > 0 {
					out.Input = append(out.Input, jsontext.Value(b.Opaque))
				} else {
					out.Input = append(out.Input, responsesMessage{string(m.Role), b.Text})
				}
			case BlockToolCall:
				if len(b.Opaque) > 0 && isObject(b.Args) {
					out.Input = append(out.Input, jsontext.Value(b.Opaque))
				} else {
					out.Input = append(out.Input, responsesCall{"function_call", b.Call, b.Tool, object(b.Args)})
				}
			case BlockToolResult:
				out.Input = append(out.Input, responsesResult{"function_call_output", b.Call, resultText(b)})
			case BlockThinking:
				if !idle[j] {
					out.Input = append(out.Input, jsontext.Value(b.Opaque))
				}
			default:
				return nil, unknownBlock(i, b)
			}
		}
	}
	return marshalBody(out)
}

// idleThinking marks the reasoning that led to nothing in its own answer, as when that was cut off. It is left out: the
// documents do not say that it may stand alone. What a later answer holds does not count. Otherwise the reasoning would
// be missing in one request and stand in the next, in front of reasoning that was made without it.
func idleThinking(blocks []Block) []bool {
	idle := make([]bool, len(blocks))
	for i := len(blocks) - 1; i >= 0; i-- {
		if blocks[i].Type != BlockThinking {
			continue
		}
		last := i == len(blocks)-1 || blocks[i+1].Answer != blocks[i].Answer
		idle[i] = last || idle[i+1]
	}
	return idle
}

// Call sends the request as a stream.
func (d *Responses) Call(ctx context.Context, req *Request, opt Options, emit func(Event)) (*Answer, error) {
	body, err := responsesBody(req, opt)
	if err != nil {
		return nil, err
	}
	return d.post(ctx, body, opt, &responsesAnswer{emit: emit, items: map[int]jsontext.Value{}})
}

type responsesAnswer struct {
	emit   func(Event)
	begun  int                    // how many items began
	items  map[int]jsontext.Value // the items that are whole, by their place
	answer Answer
}

type responsesEvent struct {
	OutputIndex int            `json:"output_index"`
	Item        jsontext.Value `json:"item"`
	Delta       string         `json:"delta"`
	Response    struct {
		Status            string      `json:"status"`
		Error             wireError   `json:"error"`
		Output            []struct{}  `json:"output"`
		Usage             openAIUsage `json:"usage"`
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
	Error wireError `json:"error"`
}

type responsesItem struct {
	Type      string `json:"type"`
	Status    string `json:"status"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}

// event takes the items when they are whole. The parts before are only for people who watch.
func (a *responsesAnswer) event(data []byte) (done bool, err error) {
	kind, err := eventType(data)
	if err != nil {
		return false, err
	}
	switch kind {
	case "error":
		return false, responsesError(data)
	case "": // the gateway writes its errors without a type
		return false, plainError(data)
	case "response.output_item.added", "response.output_item.done", "response.output_text.delta", "response.refusal.delta",
		"response.reasoning_summary_text.delta", "response.completed", "response.incomplete", "response.failed":
	default:
		return false, nil
	}
	var e responsesEvent
	if err := json.Unmarshal(data, &e); err != nil {
		return false, fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	switch kind {
	case "response.output_text.delta", "response.refusal.delta":
		tell(a.emit, Event{Type: BlockText, Text: e.Delta})
	case "response.reasoning_summary_text.delta":
		tell(a.emit, Event{Type: BlockThinking, Text: e.Delta})
	case "response.output_item.added":
		if e.OutputIndex != a.begun {
			return false, fmt.Errorf("%w: item %d begins in the wrong place", ErrAnswer, e.OutputIndex)
		}
		a.begun++
		var item responsesItem
		if err := json.Unmarshal(e.Item, &item); err != nil {
			return false, fmt.Errorf("%w: %w", ErrAnswer, err)
		}
		if item.Type == "function_call" {
			tell(a.emit, Event{Type: BlockToolCall, Call: item.CallID, Tool: item.Name})
		}
	case "response.output_item.done":
		if _, twice := a.items[e.OutputIndex]; twice || e.OutputIndex < 0 || e.OutputIndex >= a.begun {
			return false, fmt.Errorf("%w: item %d is not open", ErrAnswer, e.OutputIndex)
		}
		a.items[e.OutputIndex] = e.Item.Clone()
	case "response.failed":
		return false, e.Response.Error.refusal()
	default:
		return true, a.end(kind, &e)
	}
	return false, nil
}

// responsesError reads the event error, which has its members at the top. The gateway puts them one level deeper.
func responsesError(data []byte) error {
	var e struct {
		wireError `json:",inline"`
		Error     wireError `json:"error"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	if e.Error.Message != "" || e.Error.Code != "" {
		return e.Error.refusal()
	}
	return e.wireError.refusal()
}

// plainError reads data that holds nothing but the member error.
func plainError(data []byte) error {
	var e struct {
		Error *wireError `json:"error"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	if e.Error == nil {
		return fmt.Errorf("%w: an event has no type", ErrAnswer)
	}
	return e.Error.refusal()
}

func (a *responsesAnswer) end(kind string, e *responsesEvent) error {
	whole := kind == "response.completed"
	if whole && len(a.items) != a.begun {
		return fmt.Errorf("%w: %d of its items have no end", ErrAnswer, a.begun-len(a.items))
	}
	r := &e.Response
	if whole && (r.Error.Code != "" || r.Error.Message != "") {
		return r.Error.refusal()
	}
	if n := len(r.Output); whole && n > 0 && n != a.begun {
		return fmt.Errorf("%w: %d of %d items came through", ErrAnswer, a.begun, n)
	}
	// The name of the event and the response must say the same. A response without a status leaves it to the name.
	stop, known, refused := log.StopDone, r.IncompleteDetails.Reason == "" && (r.Status == "" || r.Status == "completed"), false
	if !whole {
		stop, known = responsesStops[r.IncompleteDetails.Reason]
	}
	for i := range a.begun {
		raw, ok := a.items[i]
		if !ok {
			continue // cut off
		}
		var item responsesItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return fmt.Errorf("%w: %w", ErrAnswer, err)
		}
		block := log.Block{Opaque: raw}
		switch item.Type {
		case "reasoning":
			block.Type = log.BlockThinking
		case "message":
			block.Type = log.BlockText
			var text strings.Builder
			for _, c := range item.Content {
				switch c.Type {
				case "output_text":
					text.WriteString(c.Text)
				case "refusal":
					text.WriteString(c.Refusal)
					refused = true
				default:
					return fmt.Errorf("%w: a message holds a part of the unknown type %.64q", ErrAnswer, c.Type)
				}
			}
			block.Text = text.String()
		case "function_call":
			if item.CallID == "" || item.Name == "" {
				return fmt.Errorf("%w: a tool call has no id or no name", ErrAnswer)
			}
			block.Type, block.Call, block.Tool, block.Args = log.BlockToolCall, item.CallID, item.Name, item.Arguments
			if block.Args == "" {
				block.Args = "{}" // a tool that takes nothing
			}
			if stop == log.StopDone {
				stop = log.StopTools
			}
			known = known && (item.Status == "" || item.Status == "completed" || !whole)
		default:
			return fmt.Errorf("%w: it holds an item of the unknown type %.64q", ErrAnswer, item.Type)
		}
		a.answer.Blocks = append(a.answer.Blocks, block)
	}
	if refused && known {
		stop = log.StopRefused
	}
	a.answer.Stop = settle(stop, known, a.answer.Blocks)
	var err error
	a.answer.Usage, err = r.Usage.neutral()
	return err
}

func (a *responsesAnswer) finish() (*Answer, error) { return &a.answer, nil }
