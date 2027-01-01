// Package standin holds a server that behaves like the providers of the doors anthropic_messages, openai_responses and
// openai_chat, for tests. It answers from a script of streams that were written by hand after the providers' documents,
// and it refuses what the providers refuse. It reads and joins the JSON by itself and shares no code with the adapters,
// so that one mistake cannot hide in both.
package standin

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
)

// Step is what one request gets. A request that the provider would refuse gets that refusal and uses no step.
type Step struct {
	// Stream is the answer as server-sent events.
	Stream []byte
	// Events is how many events of the stream are sent before the connection breaks. 0 sends them all.
	Events int
	// CallID and ServedModel become the headers of the gateway of Odin.
	CallID      string
	ServedModel string
	// Ceiling is what the answer says of the ceiling that holds. 0 says nothing.
	Ceiling int64

	// Status answers with an error in place of a stream.
	Status int
	// Code is the code of the error, such as ceiling_reached or rate_limited. A provider gives none.
	Code       string
	Message    string
	Details    map[string]any
	RetryAfter int
}

// Request is a request that came in.
type Request struct {
	Header http.Header
	Body   []byte
}

// Server answers with its steps in order. Start it with net/http/httptest.
type Server struct {
	mu       sync.Mutex
	steps    []Step
	requests []Request
	given    []given
	lost     int
}

// given is a thinking block that went out, with what stood before it.
type given struct {
	block    any
	before   conversation
	previous any
}

// conversation is what the provider binds thinking to. The thinking itself is kept apart, since it is no content.
type conversation struct {
	System, Tools any
	Content       []content
}

type content struct {
	Role  string
	Block any
}

// New gives a server with a script.
func New(steps ...Step) *Server { return &Server{steps: steps} }

// Requests gives the requests so far, in their order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Lost says how many reasoning items of the door openai_responses came back behind changed content. That provider refuses
// no such request: it leaves the item out, and only says so in the answer.
func (s *Server) Lost() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lost
}

type refusal struct {
	status  int
	kind    string
	message string
}

func bad(format string, args ...any) *refusal {
	return &refusal{http.StatusBadRequest, "invalid_request_error", fmt.Sprintf(format, args...)}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, Request{Header: r.Header.Clone(), Body: body})
	messages := r.URL.Path == "/v1/messages"
	var sent conversation
	var previous any
	var no *refusal
	switch r.URL.Path {
	case "/v1/messages":
		sent, previous, no = s.check(r, body)
	case "/v1/responses":
		sent, no = s.checkResponses(r, body)
	case "/v1/chat/completions":
		no = checkChat(r, body)
	default:
		no = &refusal{http.StatusNotFound, "not_found_error", "Not found."}
	}
	var step Step
	switch {
	case no != nil:
	case len(s.steps) == 0:
		no = &refusal{http.StatusInternalServerError, "api_error", "The script has no answer left."}
	default:
		step = s.steps[0]
		s.steps = s.steps[1:]
	}
	var events [][]byte
	if no == nil && step.Status == 0 {
		events = bytes.SplitAfter(step.Stream, []byte("\n\n"))
		if step.Events > 0 {
			events = events[:min(step.Events, len(events))]
		}
		switch r.URL.Path {
		case "/v1/messages":
			s.remember(events, sent, previous)
		case "/v1/responses":
			s.rememberResponses(events, sent)
		}
	}
	s.mu.Unlock()

	if no != nil {
		writeError(w, messages, no.status, map[string]any{"type": no.kind, "message": no.message})
		return
	}
	if step.CallID != "" {
		w.Header().Set("odin-call-id", step.CallID)
	}
	if step.ServedModel != "" {
		w.Header().Set("odin-served-model", step.ServedModel)
	}
	if step.Ceiling > 0 {
		w.Header().Set("odin-run-ceiling-in-force", strconv.FormatInt(step.Ceiling, 10))
	}
	if step.Status != 0 {
		if step.RetryAfter > 0 {
			w.Header().Set("retry-after", strconv.Itoa(step.RetryAfter))
		}
		e := map[string]any{"type": errorType(step.Status), "message": step.Message}
		if step.Code != "" {
			e["code"] = step.Code
		}
		if step.Details != nil {
			e["details"] = step.Details
		}
		writeError(w, messages, step.Status, e)
		return
	}
	w.Header().Set("content-type", "text/event-stream; charset=utf-8")
	for _, e := range events {
		_, _ = w.Write(e)
		_ = http.NewResponseController(w).Flush()
	}
	if step.Events > 0 {
		panic(http.ErrAbortHandler) // breaks the connection
	}
}

func errorType(status int) string {
	switch status {
	case 400:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 429:
		return "rate_limit_error"
	case 529:
		return "overloaded_error"
	}
	return "api_error"
}

func writeError(w http.ResponseWriter, messages bool, status int, e map[string]any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{"error": e}
	if messages {
		body["type"] = "error"
	} else {
		for _, name := range []string{"param", "code"} {
			if _, ok := e[name]; !ok {
				e[name] = nil
			}
		}
	}
	_ = json.MarshalWrite(w, body)
}

// check refuses what the provider refuses. It gives the conversation and its last thinking block.
func (s *Server) check(r *http.Request, body []byte) (conversation, any, *refusal) {
	var none conversation
	switch {
	case r.Header.Get("x-api-key") == "":
		return none, nil, &refusal{http.StatusUnauthorized, "authentication_error", "x-api-key header is required"}
	case r.Header.Get("anthropic-version") == "":
		return none, nil, bad("anthropic-version: header is required")
	}
	var v struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		Stream    bool   `json:"stream"`
		System    any    `json:"system"`
		Tools     any    `json:"tools"`
		Messages  []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return none, nil, bad("%v", err)
	}
	if v.Model == "" || v.MaxTokens < 1 || !v.Stream || len(v.Messages) == 0 {
		return none, nil, bad("model, max_tokens, stream and messages are required here")
	}
	if n := bytes.Count(body, []byte(`"cache_control":`)); n > 4 {
		return none, nil, bad("A maximum of 4 blocks with cache_control may be provided. Found %d.", n)
	}

	now := conversation{System: withoutCache(v.System), Tools: withoutCache(v.Tools)}
	var previous any
	var waiting []string // the calls of the last message, whose results come first in the next
	for i, m := range v.Messages {
		if want := []string{"user", "assistant"}[i%2]; m.Role != want {
			return none, nil, bad("messages.%d: the role is %q and not %q", i, m.Role, want)
		}
		results := map[string]bool{}
		var calls []string
		for j, b := range m.Content {
			at := fmt.Sprintf("messages.%d.content.%d", i, j)
			switch b["type"] {
			case "text":
				// Of an answer the documents only say that it goes back as it came.
				if t, _ := b["text"].(string); m.Role == "user" && strings.TrimSpace(t) == "" {
					return none, nil, bad("%s: text content blocks must contain non-whitespace text", at)
				}
			case "tool_use":
				id, _ := b["id"].(string)
				if _, ok := b["input"].(map[string]any); !ok || id == "" || m.Role != "assistant" {
					return none, nil, bad("%s.input: Input should be an object", at)
				}
				calls = append(calls, id)
			case "tool_result":
				id, _ := b["tool_use_id"].(string)
				if len(results) != j || results[id] || m.Role != "user" {
					return none, nil, bad("%s: tool_result blocks come first, one for each tool_use", at)
				}
				results[id] = true
			case "thinking", "redacted_thinking":
				if b["cache_control"] != nil || m.Role != "assistant" {
					return none, nil, bad("%s: cache_control cannot be set on thinking blocks", at)
				}
				if no := s.bound(at, b, now, previous); no != nil {
					return none, nil, no
				}
				previous = any(b)
				continue
			default:
				return none, nil, bad("%s: unknown type %v", at, b["type"])
			}
			now.Content = append(now.Content, content{m.Role, withoutCache(b)})
		}
		if len(results) != len(waiting) {
			return none, nil, bad("messages.%d: `tool_use` ids were found without `tool_result` blocks immediately after", i)
		}
		for _, id := range waiting {
			if !results[id] {
				return none, nil, bad("messages.%d: `tool_use` ids were found without `tool_result` blocks immediately after: %s", i, id)
			}
		}
		waiting = calls
	}
	if len(waiting) > 0 {
		return none, nil, bad("`tool_use` ids were found without `tool_result` blocks immediately after")
	}
	return now, previous, nil
}

// bound compares what stands before a thinking block with what stood there when it was given out. The oldest thinking may
// be left out, so the first block of a request is not asked for the one before it. A script can give the same block twice,
// and then one fitting record is enough.
func (s *Server) bound(at string, block any, now conversation, previous any) *refusal {
	known := false
	for _, g := range s.given {
		if !reflect.DeepEqual(g.block, block) {
			continue
		}
		if reflect.DeepEqual(g.before, now) && (previous == nil || reflect.DeepEqual(g.previous, previous)) {
			return nil
		}
		known = true
	}
	if known {
		return bad("%s: Invalid `signature` in `thinking` block. The block is bound to a different conversation.", at)
	}
	return bad("%s: Invalid `signature` in `thinking` block", at)
}

// remember puts the blocks of an answer together and keeps its thinking.
func (s *Server) remember(events [][]byte, sent conversation, previous any) {
	now := conversation{sent.System, sent.Tools, append([]content(nil), sent.Content...)}
	var block map[string]any
	var input strings.Builder
	for _, e := range events {
		_, data, ok := bytes.Cut(e, []byte("data: "))
		if !ok {
			continue
		}
		var v struct {
			Type  string         `json:"type"`
			Block map[string]any `json:"content_block"`
			Delta map[string]any `json:"delta"`
		}
		if json.Unmarshal(jsontext.Value(data), &v) != nil {
			continue // a stream may be broken on purpose
		}
		if v.Type == "content_block_start" {
			block = v.Block
			input.Reset()
		}
		if block == nil {
			continue
		}
		switch v.Type {
		case "content_block_delta":
			for from, to := range map[string]string{"text": "text", "thinking": "thinking", "signature": "signature"} {
				if part, ok := v.Delta[from].(string); ok {
					old, _ := block[to].(string)
					block[to] = old + part
				}
			}
			part, _ := v.Delta["partial_json"].(string)
			input.WriteString(part)
		case "content_block_stop":
			switch block["type"] {
			case "thinking", "redacted_thinking":
				before := now
				before.Content = append([]content(nil), now.Content...)
				s.given = append(s.given, given{block: any(block), before: before, previous: previous})
				previous = any(block)
				continue
			case "tool_use":
				if input.Len() > 0 {
					var args any
					_ = json.Unmarshal([]byte(input.String()), &args)
					block["input"] = args
				}
			}
			now.Content = append(now.Content, content{"assistant", any(block)})
		}
	}
}

// withoutCache gives a copy of parsed JSON without the member cache_control of a block or a tool.
func withoutCache(v any) any {
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = withoutCache(v[i])
		}
		return out
	case map[string]any:
		out := maps.Clone(v)
		delete(out, "cache_control")
		return any(out)
	}
	return v
}
