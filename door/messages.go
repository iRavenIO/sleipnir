package door

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/iRavenIO/sleipnir/log"
)

// Messages is the door anthropic_messages. The names of its fields are those of the provider's documents:
//
//   - https://platform.claude.com/docs/en/build-with-claude/streaming
//   - https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons
//   - https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls
//   - https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks
type Messages struct{ caller }

const messagesVersion = "2026-10-21"

// NewMessages gives the door at base, to which it adds /v1/messages.
func NewMessages(base, key string) *Messages {
	return &Messages{newCaller(base, "/v1/messages", func(h http.Header) {
		h.Set("x-api-key", key)
		h.Set("anthropic-version", messagesVersion)
	})}
}

// messagesStops maps each stop_reason of the documents.
var messagesStops = map[string]log.Stop{
	"end_turn":                      log.StopDone,
	"stop_sequence":                 log.StopDone,
	"tool_use":                      log.StopTools,
	"max_tokens":                    log.StopLength,
	"server_timeout":                log.StopLength, // "Treat the response as truncated."
	"model_context_window_exceeded": log.StopWindow,
	"pause_turn":                    log.StopPaused,
	"refusal":                       log.StopRefused,
	"schema_enforcement_failed":     log.StopInvalid, // "Discard the response, and don't run its tool calls."
}

type cacheControl struct {
	Type string `json:"type"`
}

type messagesTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	InputSchema jsontext.Value `json:"input_schema"`
	Cache       *cacheControl  `json:"cache_control,omitzero"`
}

type messagesText struct {
	Type  string        `json:"type"`
	Text  string        `json:"text"`
	Cache *cacheControl `json:"cache_control,omitzero"`
}

type messagesCall struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input jsontext.Value `json:"input"`
	Cache *cacheControl  `json:"cache_control,omitzero"`
}

type messagesResult struct {
	Type    string        `json:"type"`
	ID      string        `json:"tool_use_id"`
	Content string        `json:"content,omitzero"`
	IsError bool          `json:"is_error,omitzero"`
	Cache   *cacheControl `json:"cache_control,omitzero"`
}

type messagesMessage struct {
	Role    Role  `json:"role"`
	Content []any `json:"content"`
}

type messagesOutput struct {
	Format messagesFormat `json:"format"`
}

type messagesFormat struct {
	Type   string         `json:"type"`
	Schema jsontext.Value `json:"schema"`
}

type messagesRequest struct {
	Model     string            `json:"model"`
	MaxTokens int               `json:"max_tokens"`
	Stream    bool              `json:"stream"`
	System    []messagesText    `json:"system,omitempty"`
	Tools     []messagesTool    `json:"tools,omitempty"`
	Output    *messagesOutput   `json:"output_config,omitempty"`
	Messages  []messagesMessage `json:"messages"`
}

// messagesBody writes a request in the form of the door.
func messagesBody(req *Request, opt Options) ([]byte, error) {
	if err := sendable(req, opt); err != nil {
		return nil, err
	}
	marks := make(map[Mark]bool, len(req.Marks))
	for _, m := range req.Marks {
		marks[m] = true
	}
	cache := func(m Mark) *cacheControl {
		if marks[m] {
			return &cacheControl{Type: "ephemeral"}
		}
		return nil
	}

	out := messagesRequest{Model: opt.Model, MaxTokens: opt.MaxTokens, Stream: true}
	for i, t := range req.Tools {
		out.Tools = append(out.Tools, messagesTool{t.Name, t.Description, t.Schema, cache(Mark{Part: PartTools, Index: i})})
	}
	if len(req.Form) > 0 {
		out.Output = &messagesOutput{messagesFormat{jsonSchema, req.Form}}
	}
	if req.System1 != "" {
		out.System = append(out.System, messagesText{Type: "text", Text: req.System1})
	}
	for i, s := range req.System2 {
		out.System = append(out.System, messagesText{"text", s, cache(Mark{Part: PartSystem2, Index: i})})
	}
	for i, m := range req.Messages {
		msg := messagesMessage{Role: m.Role}
		for j, b := range m.Blocks {
			mark := cache(Mark{Part: PartMessages, Index: i, Block: j})
			switch b.Type {
			case BlockText:
				msg.Content = append(msg.Content, messagesText{"text", b.Text, mark})
			case BlockToolCall:
				msg.Content = append(msg.Content, messagesCall{"tool_use", b.Call, b.Tool, jsontext.Value(object(b.Args)), mark})
			case BlockToolResult:
				msg.Content = append(msg.Content, messagesResult{"tool_result", b.Call, b.Text, b.IsError, mark})
			case BlockThinking:
				// The bytes of the provider, in their place. A mark here would be refused.
				msg.Content = append(msg.Content, jsontext.Value(b.Opaque))
			default:
				return nil, fmt.Errorf("%w: message %d holds a block of the unknown type %.64q", ErrRequest, i, string(b.Type))
			}
		}
		out.Messages = append(out.Messages, msg)
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRequest, err)
	}
	return body, nil
}

// Call sends the request as a stream.
func (d *Messages) Call(ctx context.Context, req *Request, opt Options, emit func(Event)) (*Answer, error) {
	body, err := messagesBody(req, opt)
	if err != nil {
		return nil, err
	}
	return d.post(ctx, body, opt, &messagesAnswer{emit: emit})
}

// messagesAnswer puts an answer together from its events.
type messagesAnswer struct {
	emit   func(Event)
	begun  bool
	blocks []log.Block
	usage  log.Usage
	reason string

	// open is the block that is still coming, or nil.
	open *messagesBlock
}

type messagesBlock struct {
	kind  string
	whole jsontext.Value // the block as it began
	call  string
	tool  string
	text  strings.Builder // text, thinking or the JSON of the arguments
	sign  strings.Builder
}

type messagesUsage struct {
	Input      *int `json:"input_tokens"`
	Output     *int `json:"output_tokens"`
	CacheRead  *int `json:"cache_read_input_tokens"`
	CacheWrite *int `json:"cache_creation_input_tokens"`
}

type messagesEvent struct {
	Type    string `json:"type"`
	Message struct {
		Usage messagesUsage `json:"usage"`
	} `json:"message"`
	Index        int            `json:"index"`
	Incomplete   bool           `json:"incomplete"`
	ContentBlock jsontext.Value `json:"content_block"`
	Delta        struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage messagesUsage `json:"usage"`
	Error wireError     `json:"error"`
}

// event takes the data of one event and says whether the answer is at its end. The provider may add kinds of events, and
// those are passed over. Inside a block nothing is passed over: a block with a hole would go back changed.
func (a *messagesAnswer) event(data []byte) (done bool, err error) {
	kind, err := eventType(data)
	if err != nil {
		return false, err
	}
	switch kind {
	case "message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta",
		"message_stop", "error":
	default:
		return false, nil
	}
	var e messagesEvent
	if err := json.Unmarshal(data, &e); err != nil {
		return false, fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	if e.Type == "error" {
		return false, e.Error.refusal()
	}
	if a.begun == (e.Type == "message_start") {
		return false, fmt.Errorf("%w: %s stands in the wrong place", ErrAnswer, e.Type)
	}
	if a.reason != "" && strings.HasPrefix(e.Type, "content_block") {
		return false, fmt.Errorf("%w: a block goes on after the stop_reason", ErrAnswer)
	}
	switch e.Type {
	case "message_start":
		a.begun = true
		return false, a.count(e.Message.Usage)
	case "content_block_start":
		if a.open != nil || e.Index != len(a.blocks) {
			return false, fmt.Errorf("%w: block %d begins in the wrong place", ErrAnswer, e.Index)
		}
		return false, a.start(e.ContentBlock)
	case "content_block_delta", "content_block_stop":
		if a.open == nil || e.Index != len(a.blocks) {
			return false, fmt.Errorf("%w: block %d is not open", ErrAnswer, e.Index)
		}
		if e.Incomplete {
			return false, fmt.Errorf("%w: block %d is incomplete", ErrAnswer, e.Index)
		}
		if e.Type == "content_block_stop" {
			return false, a.stop()
		}
		return false, a.delta(&e)
	case "message_delta":
		if r := e.Delta.StopReason; r != "" {
			if a.reason != "" && a.reason != r {
				return false, fmt.Errorf("%w: it has two stop_reasons", ErrAnswer)
			}
			a.reason = r
		}
		return false, a.count(e.Usage)
	}
	return true, nil
}

// count takes the numbers that are there. Each is the whole count so far and no addition.
func (a *messagesAnswer) count(u messagesUsage) error {
	for _, n := range []struct {
		from *int
		to   *int
	}{{u.Input, &a.usage.Input}, {u.Output, &a.usage.Output}, {u.CacheRead, &a.usage.CacheRead}, {u.CacheWrite, &a.usage.CacheWrite}} {
		if n.from == nil {
			continue
		}
		if *n.from < 0 {
			return fmt.Errorf("%w: a count of tokens is under 0", ErrAnswer)
		}
		*n.to = *n.from
	}
	return nil
}

func (a *messagesAnswer) start(whole jsontext.Value) error {
	var v struct {
		Type string `json:"type"`
		Text string `json:"text"`
		ID   string `json:"id"`
		Name string `json:"name"`
		// A thinking block may begin with a part of both.
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
	}
	if err := json.Unmarshal(whole, &v); err != nil {
		return fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	b := &messagesBlock{kind: v.Type, whole: whole.Clone(), call: v.ID, tool: v.Name}
	switch v.Type {
	case "text":
		b.text.WriteString(v.Text)
		a.tell(Event{Type: BlockText, Text: v.Text})
	case "thinking":
		b.text.WriteString(v.Thinking)
		b.sign.WriteString(v.Signature)
		a.tell(Event{Type: BlockThinking, Text: v.Thinking})
	case "redacted_thinking":
	case "tool_use":
		if v.ID == "" || v.Name == "" {
			return fmt.Errorf("%w: a tool call has no id or no name", ErrAnswer)
		}
		a.tell(Event{Type: BlockToolCall, Call: v.ID, Tool: v.Name})
	default:
		return fmt.Errorf("%w: it holds a block of the unknown type %.64q", ErrAnswer, v.Type)
	}
	a.open = b
	return nil
}

func (a *messagesAnswer) delta(e *messagesEvent) error {
	b := a.open
	switch d := &e.Delta; {
	case b.kind == "text" && d.Type == "text_delta":
		b.text.WriteString(d.Text)
		a.tell(Event{Type: BlockText, Text: d.Text})
	case b.kind == "tool_use" && d.Type == "input_json_delta":
		b.text.WriteString(d.PartialJSON)
	case b.kind == "thinking" && d.Type == "thinking_delta":
		b.text.WriteString(d.Thinking)
		a.tell(Event{Type: BlockThinking, Text: d.Thinking})
	case b.kind == "thinking" && d.Type == "signature_delta":
		b.sign.WriteString(d.Signature)
	default:
		return fmt.Errorf("%w: a block of the type %s got a %.64q", ErrAnswer, b.kind, d.Type)
	}
	return nil
}

func (a *messagesAnswer) stop() error {
	b := a.open
	a.open = nil
	switch b.kind {
	case "text":
		a.blocks = append(a.blocks, log.Block{Type: log.BlockText, Text: b.text.String()})
	case "tool_use":
		args := b.text.String()
		if args == "" {
			// No part came, so the arguments are those that the block began with: {} for a tool that takes none.
			var v struct {
				Input jsontext.Value `json:"input"`
			}
			if err := json.Unmarshal(b.whole, &v); err != nil {
				return fmt.Errorf("%w: %w", ErrAnswer, err)
			}
			args = string(v.Input)
		}
		a.blocks = append(a.blocks, log.Block{Type: log.BlockToolCall, Call: b.call, Tool: b.tool, Args: args})
	default:
		opaque := b.whole
		if b.kind == "thinking" {
			var err error
			if opaque, err = withStrings(b.whole, map[string]string{"thinking": b.text.String(), "signature": b.sign.String()}); err != nil {
				return fmt.Errorf("%w: %w", ErrAnswer, err)
			}
		}
		a.blocks = append(a.blocks, log.Block{Type: log.BlockThinking, Opaque: opaque})
	}
	return nil
}

// finish gives the answer after its last event. The document allows a tool call to stay open to the end, and only that,
// so it is closed here. Whether its arguments are whole is for the one who runs it to check.
func (a *messagesAnswer) finish() (*Answer, error) {
	if a.open != nil {
		if a.open.kind != "tool_use" {
			return nil, fmt.Errorf("%w: a block of the type %s has no end", ErrAnswer, a.open.kind)
		}
		if err := a.stop(); err != nil {
			return nil, err
		}
	}
	if a.reason == "" {
		return nil, fmt.Errorf("%w: it has no stop_reason", ErrAnswer)
	}
	stop, ok := messagesStops[a.reason]
	return &Answer{Blocks: a.blocks, Stop: settle(stop, ok, a.blocks), Usage: a.usage}, nil
}

func (a *messagesAnswer) tell(e Event) {
	tell(a.emit, e)
}

// withStrings gives the object with new values for some members. All else stays as it is, also members that this program
// does not know.
func withStrings(object jsontext.Value, set map[string]string) (jsontext.Value, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(object))
	var out bytes.Buffer
	enc := jsontext.NewEncoder(&out)
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil, errors.New("a block is no object")
	}
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return nil, err
	}
	member := func(name string, value jsontext.Value) error {
		if err := enc.WriteToken(jsontext.String(name)); err != nil {
			return err
		}
		return enc.WriteValue(value)
	}
	quoted := func(s string) (jsontext.Value, error) { return jsontext.AppendQuote(nil, s) }
	for dec.PeekKind() == '"' {
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		name := tok.String()
		value, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		if s, ok := set[name]; ok {
			delete(set, name)
			if value, err = quoted(s); err != nil {
				return nil, err
			}
		}
		if err := member(name, value); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"thinking", "signature"} {
		s, ok := set[name]
		if !ok {
			continue
		}
		value, err := quoted(s)
		if err != nil {
			return nil, err
		}
		if err := member(name, value); err != nil {
			return nil, err
		}
	}
	if err := enc.WriteToken(jsontext.EndObject); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(out.Bytes()), nil
}
