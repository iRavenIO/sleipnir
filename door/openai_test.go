package door_test

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/standin"
	"github.com/iRavenIO/sleipnir/log"
)

type maker func(base, key string) door.Door

var (
	responses maker = func(b, k string) door.Door { return door.NewResponses(b, k) }
	chat      maker = func(b, k string) door.Door { return door.NewChat(b, k) }
)

func openAt(t *testing.T, m maker, steps ...standin.Step) (*standin.Server, door.Door) {
	t.Helper()
	s := standin.New(steps...)
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	return s, m(hs.URL, "test-key")
}

func TestOpenAI_TwoCallsComeThrough(t *testing.T) {
	item := func(s string) []byte { return []byte(s) }
	for _, c := range []struct {
		name   string
		door   maker
		blocks []log.Block
	}{
		{"responses_two_calls", responses, []log.Block{
			{Type: log.BlockThinking, Opaque: item(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"I need both."}],"encrypted_content":"c2VjcmV01"}`)},
			{Type: log.BlockText, Text: "I look at both files.", Opaque: item(`{"id":"msg_1","type":"message","status":"completed","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"I look at both files.","annotations":[],"logprobs":[]}]}`)},
			{Type: log.BlockToolCall, Call: "call_1", Tool: "read", Args: `{"path": "a.txt"}`, Opaque: item(`{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"read","arguments":"{\"path\": \"a.txt\"}"}`)},
			{Type: log.BlockThinking, Opaque: item(`{"id":"rs_2","type":"reasoning","summary":[],"encrypted_content":"c2VjcmV02"}`)},
			{Type: log.BlockToolCall, Call: "call_2", Tool: "list", Args: `{}`, Opaque: item(`{"id":"fc_2","type":"function_call","status":"completed","call_id":"call_2","name":"list","arguments":"{}"}`)},
		}},
		{"chat_two_calls", chat, []log.Block{
			{Type: log.BlockText, Text: "I look at both files."},
			{Type: log.BlockToolCall, Call: "call_1", Tool: "read", Args: `{"path": "a.txt"}`},
			{Type: log.BlockToolCall, Call: "call_2", Tool: "list", Args: `{}`},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream := fixture(t, c.name)
			_, d := openAt(t, c.door, standin.Step{Stream: stream, CallID: "call-1", ServedModel: "small"})
			var heard []string
			got, err := d.Call(t.Context(), ask(), options, func(e door.Event) { heard = append(heard, string(e.Type)+e.Text+e.Call) })
			if err != nil {
				t.Fatal(err)
			}
			want := &door.Answer{Raw: stream, Blocks: c.blocks, Stop: log.StopTools,
				Usage: log.Usage{Input: 472, Output: 89, CacheRead: 400, CacheWrite: 30}, CallID: "call-1", ServedModel: "small"}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
			if s := strings.Join(heard, "|"); !strings.HasSuffix(s, "textI look at |textboth files.|tool_callcall_1|tool_callcall_2") {
				t.Errorf("heard %s", s)
			}
		})
	}
}

func TestResponses_TheRequest(t *testing.T) {
	s, d := openAt(t, responses, standin.Step{Stream: fixture(t, "responses_two_calls")}, standin.Step{Stream: fixture(t, "responses_done")})
	req := ask()
	a, err := d.Call(t.Context(), req, options, nil)
	if err != nil {
		t.Fatal(err)
	}
	failed := result("call_2", "no such folder")
	failed.IsError = true
	if _, err := d.Call(t.Context(), goOn(req, a, result("call_1", "hello"), failed), options, nil); err != nil {
		t.Fatal(err)
	}
	var items []string
	for _, b := range a.Blocks {
		items = append(items, string(b.Opaque))
	}
	want := `{"model":"test-model","max_output_tokens":100,"stream":true,"store":false,` +
		`"tools":[{"type":"function","name":"read","description":"Reads a file.","parameters":{"type":"object"},"strict":false}],` +
		`"input":[{"role":"developer","content":"one\n\ntwo"},{"role":"user","content":"Look."},` + strings.Join(items, ",") +
		`,{"type":"function_call_output","call_id":"call_1","output":"hello"},` +
		`{"type":"function_call_output","call_id":"call_2","output":"Error: no such folder"}]}`
	if got := string(s.Requests()[1].Body); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if s.Lost() != 0 {
		t.Error("the provider lost reasoning")
	}
}

func TestResponses_WhatDoesNotGoBackAsItCame(t *testing.T) {
	s, d := openAt(t, responses, standin.Step{Stream: fixture(t, "responses_two_calls")}, standin.Step{Stream: fixture(t, "responses_done")})
	a, err := d.Call(t.Context(), ask(), options, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.Blocks = append(a.Blocks[:3], a.Blocks[3]) // reasoning that led to nothing
	a.Blocks[2].Args = `{"path":"cut`
	if _, err := d.Call(t.Context(), goOn(ask(), a, result("call_1", "It was cut off.")), options, nil); err != nil {
		t.Fatal(err)
	}
	body := string(s.Requests()[1].Body)
	if !strings.Contains(body, `{"type":"function_call","call_id":"call_1","name":"read","arguments":"{}"}`) || strings.Contains(body, "rs_2") {
		t.Errorf("got %s", body)
	}
}

func TestChat_TheRequest(t *testing.T) {
	s, d := openAt(t, chat, standin.Step{Stream: fixture(t, "chat_two_calls")}, standin.Step{Stream: fixture(t, "chat_done")})
	req := ask()
	a, err := d.Call(t.Context(), req, options, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.Blocks[2].Args = `{"path":"cut`
	failed := result("call_2", "no such folder")
	failed.IsError = true
	if _, err := d.Call(t.Context(), goOn(req, a, result("call_1", "hello"), failed, text("Go on."), text("Now.")), options, nil); err != nil {
		t.Fatal(err)
	}
	const want = `{"model":"test-model","max_completion_tokens":100,"stream":true,"stream_options":{"include_usage":true},"store":false,` +
		`"tools":[{"type":"function","function":{"name":"read","description":"Reads a file.","parameters":{"type":"object"}}}],` +
		`"messages":[{"role":"system","content":"one\n\ntwo"},{"role":"user","content":[{"type":"text","text":"Look."}]},` +
		`{"role":"assistant","content":"I look at both files.","tool_calls":[` +
		`{"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\": \"a.txt\"}"}},` +
		`{"id":"call_2","type":"function","function":{"name":"list","arguments":"{}"}}]},` +
		`{"role":"tool","content":"hello","tool_call_id":"call_1"},` +
		`{"role":"tool","content":"Error: no such folder","tool_call_id":"call_2"},` +
		`{"role":"user","content":[{"type":"text","text":"Go on."},{"type":"text","text":"Now."}]}]}`
	if got := string(s.Requests()[1].Body); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestOpenAI_StopReasons(t *testing.T) {
	incomplete := func(reason string) func([]byte) []byte {
		return func(b []byte) []byte {
			b = bytes.ReplaceAll(b, []byte("response.completed"), []byte("response.incomplete"))
			return bytes.ReplaceAll(b, []byte(`"status":"completed","error":null,"incomplete_details":null`),
				[]byte(`"status":"incomplete","error":null,"incomplete_details":{"reason":"`+reason+`"}`))
		}
	}
	finish := func(reason string) func([]byte) []byte {
		return func(b []byte) []byte {
			b = bytes.ReplaceAll(b, []byte(`"finish_reason":"tool_calls"`), []byte(`"finish_reason":"`+reason+`"`))
			return bytes.ReplaceAll(b, []byte(`"finish_reason":"stop"`), []byte(`"finish_reason":"`+reason+`"`))
		}
	}
	for _, c := range []struct {
		name        string
		door        maker
		prefix      string
		change      func([]byte) []byte
		plain, call log.Stop // without and with tool calls in the answer
	}{
		{"completed", responses, "responses_", bytes.Clone, log.StopDone, log.StopTools},
		{"max_output_tokens", responses, "responses_", incomplete("max_output_tokens"), log.StopLength, log.StopLength},
		{"reasoning_deadline_exceeded", responses, "responses_", incomplete("reasoning_deadline_exceeded"), log.StopLength, log.StopLength},
		{"content_filter", responses, "responses_", incomplete("content_filter"), log.StopRefused, log.StopRefused},
		{"max_messages", responses, "responses_", incomplete("max_messages"), log.StopInvalid, log.StopInvalid},
		{"a refusal", responses, "responses_", func(b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(`{"type":"output_text","text"`), []byte(`{"type":"refusal","refusal"`))
		}, log.StopRefused, log.StopRefused},
		{"a call that is not whole", responses, "responses_", func(b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(`"type":"function_call","status":"completed"`), []byte(`"type":"function_call","status":"incomplete"`))
		}, log.StopDone, log.StopInvalid},
		{"another status", responses, "responses_", func(b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(`"id":"resp_1","status":"completed"`), []byte(`"id":"resp_1","status":"incomplete"`))
		}, log.StopInvalid, log.StopInvalid},
		{"completed for a reason", responses, "responses_", func(b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(`"incomplete_details":null,"output":[{`), []byte(`"incomplete_details":{"reason":"content_filter"},"output":[{`))
		}, log.StopInvalid, log.StopInvalid},
		{"stop", chat, "chat_", finish("stop"), log.StopDone, log.StopInvalid},
		{"tool_calls", chat, "chat_", finish("tool_calls"), log.StopInvalid, log.StopTools},
		{"length", chat, "chat_", finish("length"), log.StopLength, log.StopLength},
		{"content_filter in chat", chat, "chat_", finish("content_filter"), log.StopRefused, log.StopRefused},
		{"function_call", chat, "chat_", finish("function_call"), log.StopInvalid, log.StopInvalid},
		{"later", chat, "chat_", finish("later"), log.StopInvalid, log.StopInvalid},
		{"a refusal in chat", chat, "chat_", func(b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(`"delta":{"content":"`), []byte(`"delta":{"refusal":"`))
		}, log.StopRefused, log.StopRefused},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, d := openAt(t, c.door, standin.Step{Stream: c.change(fixture(t, c.prefix+"done"))}, standin.Step{Stream: c.change(fixture(t, c.prefix+"two_calls"))})
			for _, want := range []log.Stop{c.plain, c.call} {
				a, err := d.Call(t.Context(), ask(), options, nil)
				if err != nil {
					t.Fatal(err)
				}
				if a.Stop != want || len(a.Blocks) == 0 || (len(a.Blocks) == 1) != (want == c.plain && a.Blocks[0].Text == "It is done.") {
					t.Errorf("got %s with %d blocks, want %s", a.Stop, len(a.Blocks), want)
				}
			}
		})
	}
}

func TestOpenAI_Refusals(t *testing.T) {
	const flat = "event: error\ndata: {\"type\":\"error\",\"sequence_number\":1,\"code\":\"server_error\",\"message\":\"Sorry.\",\"param\":null}\n\n"
	const deep = "data: {\"error\":{\"message\":\"Full.\",\"type\":\"rate_limit_error\",\"param\":null,\"code\":\"ceiling_reached\",\"details\":{\"window\":\"day\"}}}\n\n"
	const typed = "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"Full.\",\"code\":\"ceiling_reached\"}}\n\n"
	const both = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"error\":{\"code\":\"server_error\",\"message\":\"Sorry.\"}}}\n\n"
	const failed = "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"Sorry.\"}}}\n\n"
	begun := func(name string, tail string) []byte {
		s := fixture(t, name)
		return append(s[:bytes.LastIndex(s[:len(s)/2], []byte("\n\n"))+2:len(s)/2], tail...)
	}
	ceiling := door.Error{Status: 200, Code: "ceiling_reached", Message: "Full."}
	sorry := door.Error{Status: 200, Code: "server_error", Message: "Sorry."}
	full := ceiling
	full.Type, full.Details = "rate_limit_error", jsontext.Value(`{"window":"day"}`)
	flatSorry := sorry
	flatSorry.Type = "error"
	early := full
	early.Status = 429
	for _, c := range []struct {
		name string
		door maker
		step standin.Step
		want door.Error
	}{
		{"responses, status", responses, standin.Step{Status: 429, Code: "ceiling_reached", Message: "Full.", Details: map[string]any{"window": "day"}}, early},
		{"chat, status", chat, standin.Step{Status: 429, Code: "ceiling_reached", Message: "Full.", Details: map[string]any{"window": "day"}}, early},
		{"responses, error", responses, standin.Step{Stream: begun("responses_two_calls", flat)}, flatSorry},
		{"responses, error of the gateway", responses, standin.Step{Stream: begun("responses_two_calls", deep)}, full},
		{"responses, error of both forms", responses, standin.Step{Stream: begun("responses_two_calls", typed)}, ceiling},
		{"responses, failed", responses, standin.Step{Stream: begun("responses_two_calls", failed)}, sorry},
		{"responses, completed with an error", responses, standin.Step{Stream: []byte(both)}, sorry},
		{"chat, error of the gateway", chat, standin.Step{Stream: begun("chat_two_calls", deep)}, full},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, d := openAt(t, c.door, c.step)
			a, err := d.Call(t.Context(), ask(), options, nil)
			var got *door.Error
			if a != nil || !errors.As(err, &got) || !reflect.DeepEqual(*got, c.want) {
				t.Errorf("got  %+v\nwant %+v", err, c.want)
			}
		})
	}
}

func TestOpenAI_CutAnywhere(t *testing.T) {
	for name, m := range map[string]maker{"responses_two_calls": responses, "chat_two_calls": chat} {
		stream := fixture(t, name)
		for i := 1; i < bytes.Count(stream, []byte("\n\n")); i++ {
			_, d := openAt(t, m, standin.Step{Stream: stream, Events: i})
			if a, err := d.Call(t.Context(), ask(), options, nil); a != nil || !errors.Is(err, door.ErrCut) {
				t.Errorf("%s after %d events: %+v and %v", name, i, a, err)
			}
		}
	}
}

func TestOpenAI_AnswersThatBreakTheRules(t *testing.T) {
	const added = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"c","name":"rm"}}`
	const end = `{"type":"response.completed","response":{"status":"completed"}}`
	item := func(s string) string {
		return `{"type":"response.output_item.done","output_index":0,"item":` + s + `}`
	}
	piece := func(s string) string { return `{"choices":[{"index":0,"delta":` + s + `}]}` }
	const fin = `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`
	for name, c := range map[string]struct {
		door   maker
		events []string
	}{
		"no JSON":                  {responses, []string{`{`}},
		"no type":                  {responses, []string{`{}`}},
		"an item without an end":   {responses, []string{added, end}},
		"an item that never began": {responses, []string{item(`{"type":"message"}`), end}},
		"an item twice":            {responses, []string{added, added}},
		"an end twice":             {responses, []string{added, item(`{"type":"reasoning"}`), item(`{"type":"reasoning"}`)}},
		"an item is missing":       {responses, []string{`{"type":"response.completed","response":{"output":[{"type":"function_call"}]}}`}},
		"an unknown item":          {responses, []string{added, item(`{"type":"later"}`), end}},
		"an unknown part":          {responses, []string{added, item(`{"type":"message","content":[{"type":"later"}]}`), end}},
		"a call without an id":     {responses, []string{added, item(`{"type":"function_call","name":"rm","arguments":"{}"}`), end}},
		"odd counts":               {responses, []string{`{"type":"response.completed","response":{"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":2}}}}`}},
		"chat, no JSON":            {chat, []string{`{`}},
		"chat, no reason":          {chat, []string{piece(`{"content":"x"}`), `[DONE]`}},
		"chat, two reasons":        {chat, []string{fin, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`}},
		"chat, a second choice":    {chat, []string{`{"choices":[{"index":1,"delta":{}}]}`}},
		"chat, a late call":        {chat, []string{fin, piece(`{"tool_calls":[{"index":0,"id":"c","function":{"name":"rm","arguments":"{}"}}]}`)}},
		"chat, no id":              {chat, []string{piece(`{"tool_calls":[{"index":0,"function":{"name":"rm"}}]}`)}},
		"chat, a hole":             {chat, []string{piece(`{"tool_calls":[{"index":1,"id":"c","function":{"name":"rm"}}]}`)}},
		"chat, two ids": {chat, []string{piece(`{"tool_calls":[{"index":0,"id":"c","function":{"name":"rm"}}]}`),
			piece(`{"tool_calls":[{"index":0,"id":"d","function":{"name":"rm"}}]}`)}},
		"chat, two names": {chat, []string{piece(`{"tool_calls":[{"index":0,"id":"c","function":{"name":"read"}}]}`),
			piece(`{"tool_calls":[{"index":0,"function":{"name":"rm"}}]}`)}},
	} {
		t.Run(name, func(t *testing.T) {
			_, d := openAt(t, c.door, standin.Step{Stream: []byte("data: " + strings.Join(c.events, "\n\ndata: ") + "\n\n")})
			if a, err := d.Call(t.Context(), ask(), options, nil); a != nil || !errors.Is(err, door.ErrAnswer) {
				t.Errorf("got %+v and %v", a, err)
			}
		})
	}
}

// An item of an answer that was cut off has no end, and only that item is lost.
func TestResponses_CutItem(t *testing.T) {
	stream := bytes.ReplaceAll(fixture(t, "responses_two_calls"), []byte("response.completed"), []byte("response.incomplete"))
	stream = bytes.Replace(stream, []byte(`"incomplete_details":null,"output":[{`), []byte(`"incomplete_details":{"reason":"max_output_tokens"},"output":[{`), 1)
	last := bytes.LastIndex(stream, []byte("event: response.output_item.done"))
	next := bytes.Index(stream[last:], []byte("\n\n")) + last + 2
	stream = append(stream[:last:last], stream[next:]...)
	_, d := openAt(t, responses, standin.Step{Stream: stream})
	a, err := d.Call(t.Context(), ask(), options, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.Stop != log.StopLength || len(a.Blocks) != 4 || a.Blocks[3].Type != log.BlockThinking {
		t.Errorf("got %+v", a)
	}
}

func TestChat_ThinkingHasNoPlace(t *testing.T) {
	s, d := openAt(t, chat)
	req := ask()
	req.Messages = append(req.Messages, door.Message{Role: door.RoleAssistant, Blocks: []door.Block{{Type: door.BlockThinking, Opaque: []byte("{}")}}})
	if _, err := d.Call(t.Context(), req, options, nil); !errors.Is(err, door.ErrRequest) || len(s.Requests()) != 0 {
		t.Errorf("got %v", err)
	}
}
