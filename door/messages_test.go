package door_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/door/standin"
	"github.com/iRavenIO/sleipnir/log"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".sse")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func open(t *testing.T, steps ...standin.Step) (*standin.Server, *door.Messages) {
	t.Helper()
	s := standin.New(steps...)
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	return s, door.NewMessages(hs.URL+"/", "test-key")
}

var options = door.Options{Model: "test-model", MaxTokens: 100}

func text(s string) door.Block { return door.Block{Type: door.BlockText, Text: s} }

func result(call, s string) door.Block {
	return door.Block{Type: door.BlockToolResult, Call: call, Text: s}
}

// ask gives a first request with one tool.
func ask() *door.Request {
	return &door.Request{
		Tools:    []door.Tool{{Name: "read", Description: "Reads a file.", Schema: jsontext.Value(`{"type":"object"}`)}},
		System1:  "one",
		System2:  []string{"two"},
		Messages: []door.Message{{Role: door.RoleUser, Blocks: []door.Block{text("Look.")}}},
	}
}

// goOn adds an answer and the next message to a request, as the loop does.
func goOn(req *door.Request, a *door.Answer, next ...door.Block) *door.Request {
	out := *req
	blocks := make([]door.Block, len(a.Blocks))
	for i, b := range a.Blocks {
		blocks[i] = door.Block{Type: door.BlockType(b.Type), Text: b.Text, Call: b.Call, Tool: b.Tool, Args: b.Args, Opaque: b.Opaque}
	}
	out.Messages = append(append([]door.Message(nil), req.Messages...),
		door.Message{Role: door.RoleAssistant, Blocks: blocks}, door.Message{Role: door.RoleUser, Blocks: next})
	return &out
}

func TestMessages_TwoCallsComeThrough(t *testing.T) {
	stream := fixture(t, "two_calls")
	_, d := open(t, standin.Step{Stream: stream, CallID: "call-1", ServedModel: "small"})
	var events []door.Event
	got, err := d.Call(t.Context(), ask(), options, func(e door.Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	want := &door.Answer{
		Raw: stream,
		Blocks: []log.Block{
			{Type: log.BlockText, Text: "I look at both files."},
			{Type: log.BlockToolCall, Call: "toolu_01", Tool: "read", Args: `{"path": "a.txt"}`},
			{Type: log.BlockToolCall, Call: "toolu_02", Tool: "list", Args: `{}`},
		},
		Stop:        log.StopTools,
		Usage:       log.Usage{Input: 472, Output: 89, CacheRead: 400, CacheWrite: 30},
		CallID:      "call-1",
		ServedModel: "small",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	wantEvents := []door.Event{
		{Type: door.BlockText, Text: "I look at "}, {Type: door.BlockText, Text: "both files."},
		{Type: door.BlockToolCall, Call: "toolu_01", Tool: "read"}, {Type: door.BlockToolCall, Call: "toolu_02", Tool: "list"},
	}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Errorf("events %+v", events)
	}
}

func TestMessages_TheRequest(t *testing.T) {
	s, d := open(t, standin.Step{Stream: fixture(t, "two_calls")}, standin.Step{Stream: fixture(t, "done")})
	req := ask()
	a, err := d.Call(t.Context(), req, options, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.Blocks[2].Args = `{"path":"cut` // arguments that were cut off go back as {}
	failed := result("toolu_02", "no such folder")
	failed.IsError = true
	req = goOn(req, a, result("toolu_01", "hello"), failed)
	req.Marks = []door.Mark{{Part: door.PartTools}, {Part: door.PartSystem2}, {Part: door.PartMessages, Index: 2, Block: 1}}
	opt := options
	opt.Header = http.Header{"Odin-Tag-Run": {"slr_1"}, "X-Api-Key": {"another"}}
	if _, err := d.Call(t.Context(), req, opt, nil); err != nil {
		t.Fatal(err)
	}
	sent := s.Requests()[1]
	const want = `{"model":"test-model","max_tokens":100,"stream":true,` +
		`"system":[{"type":"text","text":"one"},{"type":"text","text":"two","cache_control":{"type":"ephemeral"}}],` +
		`"tools":[{"name":"read","description":"Reads a file.","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"Look."}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"I look at both files."},` +
		`{"type":"tool_use","id":"toolu_01","name":"read","input":{"path":"a.txt"}},` +
		`{"type":"tool_use","id":"toolu_02","name":"list","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"hello"},` +
		`{"type":"tool_result","tool_use_id":"toolu_02","content":"no such folder","is_error":true,"cache_control":{"type":"ephemeral"}}]}]}`
	if string(sent.Body) != want {
		t.Errorf("got  %s\nwant %s", sent.Body, want)
	}
	if h := sent.Header; h.Get("odin-tag-run") != "slr_1" || h.Get("x-api-key") != "test-key" || h.Get("anthropic-version") == "" {
		t.Errorf("headers %v", h)
	}
}

func TestMessages_StopReasons(t *testing.T) {
	for _, c := range []struct {
		reason      string
		plain, call log.Stop // without and with a tool call in the answer
	}{
		{"end_turn", log.StopDone, log.StopInvalid},
		{"stop_sequence", log.StopDone, log.StopInvalid},
		{"tool_use", log.StopInvalid, log.StopTools},
		{"max_tokens", log.StopLength, log.StopLength},
		{"server_timeout", log.StopLength, log.StopLength},
		{"model_context_window_exceeded", log.StopWindow, log.StopWindow},
		{"pause_turn", log.StopPaused, log.StopPaused},
		{"refusal", log.StopRefused, log.StopRefused},
		{"schema_enforcement_failed", log.StopInvalid, log.StopInvalid},
		{"a_later_reason", log.StopInvalid, log.StopInvalid},
	} {
		t.Run(c.reason, func(t *testing.T) {
			reason := []byte(`"stop_reason":"` + c.reason + `"`)
			_, d := open(t,
				standin.Step{Stream: bytes.ReplaceAll(fixture(t, "done"), []byte(`"stop_reason":"end_turn"`), reason)},
				standin.Step{Stream: bytes.ReplaceAll(fixture(t, "two_calls"), []byte(`"stop_reason":"tool_use"`), reason)})
			for _, want := range []log.Stop{c.plain, c.call} {
				a, err := d.Call(t.Context(), ask(), options, nil)
				if err != nil {
					t.Fatal(err)
				}
				if a.Stop != want {
					t.Errorf("got %s, want %s", a.Stop, want)
				}
			}
		})
	}
}

func TestMessages_ThinkingGoesBack(t *testing.T) {
	_, d := open(t, standin.Step{Stream: fixture(t, "thinking")}, standin.Step{Stream: fixture(t, "done")})
	req := ask()
	a, err := d.Call(t.Context(), req, options, nil)
	if err != nil {
		t.Fatal(err)
	}
	var opaque []string
	for _, b := range a.Blocks {
		if b.Type == log.BlockThinking {
			opaque = append(opaque, string(b.Opaque))
		}
	}
	want := []string{
		`{"type":"thinking","thinking":"","signature":"c2lnMQ==","later":[1]}`,
		`{"type":"redacted_thinking","data":"cmVkMQ=="}`,
		`{"type":"thinking","thinking":"One file is enough.","signature":"c2lnMg=="}`,
	}
	if !reflect.DeepEqual(opaque, want) {
		t.Errorf("got  %q\nwant %q", opaque, want)
	}
	if _, err := d.Call(t.Context(), goOn(req, a, result("toolu_03", "hello")), options, nil); err != nil {
		t.Errorf("the thinking was refused: %v", err)
	}
}

func TestMessages_BoundThinking(t *testing.T) {
	thinking := func(r *door.Request) []door.Block { return r.Messages[1].Blocks }
	for _, c := range []struct {
		name   string
		change func(r *door.Request)
		ok     bool
	}{
		{"nothing", func(*door.Request) {}, true},
		{"a mark", func(r *door.Request) { r.Marks = []door.Mark{{Part: door.PartTools}, {Part: door.PartMessages}} }, true},
		{"the oldest thinking left out", func(r *door.Request) { r.Messages[1].Blocks = thinking(r)[1:] }, true},
		{"all thinking left out", func(r *door.Request) {
			b := thinking(r)
			r.Messages[1].Blocks = []door.Block{b[2], b[4]}
		}, true},
		{"the system text", func(r *door.Request) { r.System1 = "other" }, false},
		{"a tool", func(r *door.Request) { r.Tools[0].Description = "Other." }, false},
		{"an earlier message", func(r *door.Request) { r.Messages[0].Blocks[0].Text = "Other." }, false},
		{"a text of the same answer", func(r *door.Request) { thinking(r)[2].Text = "Other." }, false},
		{"thinking between others left out", func(r *door.Request) {
			b := thinking(r)
			r.Messages[1].Blocks = []door.Block{b[0], b[2], b[3], b[4]}
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, d := open(t, standin.Step{Stream: fixture(t, "thinking")}, standin.Step{Stream: fixture(t, "done")})
			a, err := d.Call(t.Context(), ask(), options, nil)
			if err != nil {
				t.Fatal(err)
			}
			next := goOn(ask(), a, result("toolu_03", "hello"))
			c.change(next)
			_, err = d.Call(t.Context(), next, options, nil)
			if c.ok != (err == nil) || errors.Is(err, door.ErrBound) == c.ok {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestMessages_OtherBadRequestIsNotBound(t *testing.T) {
	_, d := open(t, standin.Step{Status: 400, Message: "messages: too many"})
	_, err := d.Call(t.Context(), ask(), options, nil)
	var refused *door.Error
	if !errors.As(err, &refused) || refused.Status != 400 || refused.Type != "invalid_request_error" || errors.Is(err, door.ErrBound) {
		t.Errorf("got %v", err)
	}
}

func TestMessages_Refusals(t *testing.T) {
	_, d := open(t,
		standin.Step{Status: 429, Code: door.CodeCeiling, Message: "Full.", Details: map[string]any{"window": "day"}, CallID: "call-2"},
		standin.Step{Status: 429, Code: door.CodeRateLimited, Message: "Slow down.", RetryAfter: 7},
		standin.Step{Status: 529, Message: "Overloaded"})
	for _, want := range []door.Error{
		{Status: 429, Type: "rate_limit_error", Code: "ceiling_reached", Message: "Full.", Details: jsontext.Value(`{"window":"day"}`), CallID: "call-2"},
		{Status: 429, Type: "rate_limit_error", Code: "rate_limited", Message: "Slow down.", RetryAfter: 7 * time.Second},
		{Status: 529, Type: "overloaded_error", Message: "Overloaded"},
	} {
		a, err := d.Call(t.Context(), ask(), options, nil)
		var got *door.Error
		if a != nil || !errors.As(err, &got) || !reflect.DeepEqual(*got, want) {
			t.Errorf("got  %+v\nwant %+v", err, want)
		}
	}
}

func TestMessages_ErrorInsideTheStream(t *testing.T) {
	_, d := open(t, standin.Step{Stream: fixture(t, "ceiling"), CallID: "call-3"})
	a, err := d.Call(t.Context(), ask(), options, nil)
	var got *door.Error
	want := door.Error{Status: 200, Type: "rate_limit_error", Code: "ceiling_reached", Message: "A spending ceiling is reached.",
		Details: jsontext.Value(`{"window":"day"}`), CallID: "call-3"}
	if a != nil || !errors.As(err, &got) || !reflect.DeepEqual(*got, want) {
		t.Errorf("got %+v and %+v", a, err)
	}
}

// Wherever the connection breaks, no part of the answer comes back.
func TestMessages_CutAnywhere(t *testing.T) {
	stream := fixture(t, "two_calls")
	n := bytes.Count(stream, []byte("\n\n"))
	for i := 1; i < n; i++ {
		_, d := open(t, standin.Step{Stream: stream, Events: i})
		if a, err := d.Call(t.Context(), ask(), options, nil); a != nil || !errors.Is(err, door.ErrCut) {
			t.Errorf("after %d events: %+v and %v", i, a, err)
		}
	}
	// A clean end in the middle is no better, even inside the last event.
	for _, s := range [][]byte{nil, stream[:len(stream)/2], stream[:len(stream)-1]} {
		_, d := open(t, standin.Step{Stream: s})
		if a, err := d.Call(t.Context(), ask(), options, nil); a != nil || !errors.Is(err, door.ErrCut) {
			t.Errorf("after %d bytes: %+v and %v", len(s), a, err)
		}
	}
}

func TestMessages_AnswersThatBreakTheRules(t *testing.T) {
	const start = `{"type":"message_start","message":{"usage":{}}}`
	const end = `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`
	const stop = `{"type":"message_stop"}`
	for name, events := range map[string][]string{
		"no JSON":     {`{`},
		"no start":    {end, stop},
		"two starts":  {start, start},
		"no reason":   {start, stop},
		"two reasons": {start, `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, stop},
		"a call after the reason": {start, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"rm","input":{}}}`},
		"thinking without an end": {start, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"ha","signature":""}}`, end, stop},
		"a text without an end":   {start, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ha"}}`, end, stop},
		"an incomplete block": {start, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"rm","input":{}}}`,
			`{"type":"content_block_stop","index":0,"incomplete":true}`},
		"a part of another block": {start, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"x"}}`},
		"a hole in the index": {start, `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
		"a block in a block": {start, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		"a part of no block":   {start, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`},
		"an unknown block":     {start, `{"type":"content_block_start","index":0,"content_block":{"type":"later"}}`},
		"a call without an id": {start, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"read","input":{}}}`},
		"an unknown part": {start, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"later"}}`},
		"a count under 0": {start, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":-1}}`},
	} {
		t.Run(name, func(t *testing.T) {
			_, d := open(t, standin.Step{Stream: []byte("data: " + strings.Join(events, "\n\ndata: ") + "\n\n")})
			if a, err := d.Call(t.Context(), ask(), options, nil); a != nil || !errors.Is(err, door.ErrAnswer) {
				t.Errorf("got %+v and %v", a, err)
			}
		})
	}
}

// The document allows the block of a call to stay open to the end.
func TestMessages_OpenCallAtTheEnd(t *testing.T) {
	stream := bytes.Replace(fixture(t, "two_calls"),
		[]byte("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n"), nil, 1)
	_, d := open(t, standin.Step{Stream: stream})
	a, err := d.Call(t.Context(), ask(), options, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Blocks) != 3 || a.Blocks[2].Args != "{}" || a.Stop != log.StopTools {
		t.Errorf("got %+v", a)
	}
}

func TestMessages_LinesWithReturns(t *testing.T) {
	_, d := open(t, standin.Step{Stream: bytes.ReplaceAll(fixture(t, "done"), []byte("\n"), []byte("\r\n"))})
	a, err := d.Call(t.Context(), ask(), options, nil)
	if err != nil || len(a.Blocks) != 1 || a.Blocks[0].Text != "It is done." {
		t.Errorf("got %+v and %v", a, err)
	}
}

// The longest answer that comes through still fits into one line of a log.
func TestMessages_LongestAnswer(t *testing.T) {
	const mark = "It is done."
	stream := fixture(t, "done")
	fill := func(n int) []byte {
		// A sign that takes six bytes in JSON, here and in the log.
		return bytes.Replace(stream, []byte(mark), bytes.Repeat([]byte(`\u0001`), n), 1)
	}
	most := (door.MaxBlocks - 100) / 6
	_, d := open(t, standin.Step{Stream: fill(most)}, standin.Step{Stream: fill(most + 100)})
	a, err := d.Call(t.Context(), ask(), options, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := json.Marshal(log.Assistant{Raw: strings.Repeat("0", 64), Blocks: a.Blocks, Stop: a.Stop, Usage: a.Usage})
	if err != nil || len(entry) > log.MaxLine-4096 {
		t.Errorf("the entry has %d bytes, %v", len(entry), err)
	}
	if _, err := d.Call(t.Context(), ask(), options, nil); !errors.Is(err, door.ErrTooLong) {
		t.Errorf("got %v", err)
	}
}

// A body without an end is given up, also when nothing of it belongs to the answer.
func TestMessages_LongestBody(t *testing.T) {
	line := append(bytes.Repeat([]byte(":"), 1<<20-1), '\n')
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		for sent := 0; sent <= door.MaxBody+8*len(line); sent += len(line) {
			if _, err := w.Write(line); err != nil {
				return
			}
		}
	}))
	defer hs.Close()
	if _, err := door.NewMessages(hs.URL, "test-key").Call(t.Context(), ask(), options, nil); !errors.Is(err, door.ErrTooLong) {
		t.Errorf("got %v", err)
	}
}

// What the other side writes into its headers must fit into a log too.
func TestMessages_OddHeaders(t *testing.T) {
	odd := "a\xffb" + strings.Repeat("x", 5000)
	_, d := open(t, standin.Step{Stream: fixture(t, "done"), CallID: odd, ServedModel: odd}, standin.Step{Status: 500, CallID: odd})
	a, err := d.Call(t.Context(), ask(), options, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{a.CallID, a.ServedModel} {
		if len(s) > 1000 || !strings.HasPrefix(s, "abx") {
			t.Errorf("a header of %d bytes came through: %.10q", len(s), s)
		}
	}
	_, err = d.Call(t.Context(), ask(), options, nil)
	var refused *door.Error
	if !errors.As(err, &refused) || len(refused.CallID) > 1000 {
		t.Errorf("got %.100v", err)
	}
}

// Something between here and the provider can answer in its own way.
func TestMessages_OddReplies(t *testing.T) {
	for _, c := range []struct {
		status     int
		kind, body string
		want       string
	}{
		{502, "text/html", "<html>Bad gateway</html>", "door: refused with status 502, unknown: <html>Bad gateway</html>"},
		{500, "application/json", `{"error":{"type":"api_error","message":"The block is bound to a different conversation"}}`,
			"door: refused with status 500, api_error: The block is bound to a different conversation"},
		{200, "application/json", string(fixture(t, "done")), `door: the answer cannot be read: it is "application/json" and no stream`},
	} {
		hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", c.kind)
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		_, err := door.NewMessages(hs.URL, "test-key").Call(t.Context(), ask(), options, nil)
		hs.Close()
		if err == nil || err.Error() != c.want || errors.Is(err, door.ErrBound) {
			t.Errorf("got  %v\nwant %s", err, c.want)
		}
	}
}

// A script may give the same answer twice in one conversation.
func TestStandin_SameThinkingTwice(t *testing.T) {
	stream := fixture(t, "thinking")
	_, d := open(t, standin.Step{Stream: stream}, standin.Step{Stream: stream}, standin.Step{Stream: fixture(t, "done")})
	req := ask()
	for range 2 {
		a, err := d.Call(t.Context(), req, options, nil)
		if err != nil {
			t.Fatal(err)
		}
		req = goOn(req, a, result("toolu_03", "hello"))
	}
	if _, err := d.Call(t.Context(), req, options, nil); err != nil {
		t.Error(err)
	}
}

func TestMessages_NothingIsSent(t *testing.T) {
	s, d := open(t)
	waits, empty, odd := ask(), ask(), ask()
	waits.Open = 1
	empty.Messages = nil
	odd.Messages[0].Blocks[0].Type = "later"
	for _, req := range []*door.Request{waits, empty, odd} {
		if _, err := d.Call(t.Context(), req, options, nil); !errors.Is(err, door.ErrRequest) {
			t.Errorf("got %v", err)
		}
	}
	if _, err := d.Call(t.Context(), ask(), door.Options{Model: "m"}, nil); !errors.Is(err, door.ErrRequest) {
		t.Errorf("got %v", err)
	}
	if n := len(s.Requests()); n != 0 {
		t.Errorf("%d requests went out", n)
	}
}

func TestMessages_KeyStaysHere(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	first := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer first.Close()
	d := door.NewMessages(first.URL, "test-key")
	_, err := d.Call(t.Context(), ask(), options, nil)
	var refused *door.Error
	if !errors.As(err, &refused) || refused.Status != http.StatusTemporaryRedirect || reached {
		t.Errorf("got %v, reached %v", err, reached)
	}
	if s := fmt.Sprintf("%+v %#v %v", d, d, err); strings.Contains(s, "test-key") {
		t.Errorf("the key is in %s", s)
	}
}

func TestMessages_NoPublicAddress(t *testing.T) {
	for _, base := range []string{"https://api.anthropic.com", "http://192.0.2.1", "http://localhost.example", "http://[2001:db8::1]:80"} {
		_, err := door.NewMessages(base, "test-key").Call(t.Context(), ask(), options, nil)
		if err == nil || !strings.Contains(err.Error(), "a test may only dial the machine itself") {
			t.Errorf("%s: %v", base, err)
		}
	}
}

func TestMessages_Cancel(t *testing.T) {
	_, d := open(t, standin.Step{Stream: fixture(t, "two_calls")})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := d.Call(ctx, ask(), options, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestFake(t *testing.T) {
	bang := errors.New("bang")
	m := fake.New(fake.Step{Answer: &door.Answer{Blocks: []log.Block{{Type: log.BlockText, Text: "Hi."}}, Stop: log.StopDone}}, fake.Step{Err: bang})
	var d door.Door = m
	req := ask()
	var heard string
	a, err := d.Call(t.Context(), req, options, func(e door.Event) { heard += e.Text })
	if err != nil || a.Stop != log.StopDone || heard != "Hi." {
		t.Errorf("got %+v, %v and %q", a, err, heard)
	}
	req.Messages[0].Blocks[0].Text = "changed later"
	if _, err := d.Call(t.Context(), req, options, nil); !errors.Is(err, bang) {
		t.Errorf("got %v", err)
	}
	if _, err := d.Call(t.Context(), req, options, nil); !errors.Is(err, fake.ErrEmpty) {
		t.Errorf("got %v", err)
	}
	calls := m.Calls()
	if len(calls) != 3 || calls[0].Request.Messages[0].Blocks[0].Text != "Look." || calls[1].Request.Messages[0].Blocks[0].Text != "changed later" {
		t.Errorf("calls %+v", calls)
	}
}

// Before anything of an answer is used, the gateway has to say that the ceiling of the run holds.
func TestCeiling(t *testing.T) {
	simple := fixture(t, "done")
	good := func(ceiling int64) standin.Step { return standin.Step{Stream: simple, Ceiling: ceiling} }
	right := map[string]any{"permission": "huginn.ceiling.run"}
	for name, c := range map[string]struct {
		step standin.Step
		want error // nil says that the call is not about the ceiling
		fine bool
	}{
		"it holds":                  {good(25), nil, true},
		"nothing said":              {good(0), door.ErrNoCeiling, false},
		"another amount":            {good(250), door.ErrNoCeiling, false},
		"the key may not set one":   {standin.Step{Status: 403, Code: "forbidden", Details: right}, door.ErrNoCeiling, false},
		"the key may not call":      {standin.Step{Status: 403, Code: "forbidden", Details: map[string]any{"permission": "huginn.call"}}, nil, false},
		"the gateway is busy":       {standin.Step{Status: 429, Code: "rate_limited"}, nil, false},
		"the gateway has a failure": {standin.Step{Status: 503, Code: "meter_unavailable"}, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, d := open(t, c.step)
			heard := 0
			opt := options
			opt.Ceiling = 25
			a, err := d.Call(t.Context(), ask(), opt, func(door.Event) { heard++ })
			if (err == nil) != c.fine || errors.Is(err, door.ErrNoCeiling) != (c.want != nil) || !c.fine && (a != nil || heard != 0) {
				t.Errorf("%v, and %d events", err, heard)
			}
			if h := s.Requests()[0].Header.Get("odin-run-ceiling"); h != "25" {
				t.Errorf("the request names the ceiling %q", h)
			}
		})
	}
}
