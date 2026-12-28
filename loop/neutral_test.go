package loop

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/standin"
	"github.com/iRavenIO/sleipnir/log"
)

// neutral says in words what happened in a run: the kinds of its entries in order, the texts, the tools with their
// effect classes, the results and the end. The logs of one task on several doors differ, because each keeps its door's
// own bytes, ids and thinking. Their neutral forms do not: a call is named by its number in the run.
func neutral(entries []log.Entry) []string {
	var out []string
	calls := map[log.CallRef]int{}
	for _, e := range entries {
		line := string(e.Body.Kind())
		switch b := e.Body.(type) {
		case *log.User:
			line += fmt.Sprintf(" %q", b.Text)
		case *log.Assistant:
			line += " " + string(b.Stop)
			for i, bl := range b.Blocks {
				switch bl.Type {
				case log.BlockText:
					line += fmt.Sprintf(" text %q", bl.Text)
				case log.BlockToolCall:
					calls[log.CallRef{Answer: e.Seq, Block: i}] = len(calls) + 1
					line += fmt.Sprintf(" call %s %s", bl.Tool, bl.Args)
				}
			}
		case *log.ToolStart:
			line += fmt.Sprintf(" of call %d, %s %s", calls[b.For], b.Tool, b.Effect)
		case *log.ToolEnd:
			if b.For != nil {
				line += fmt.Sprintf(" of call %d", calls[*b.For])
			} else {
				line += fmt.Sprintf(" of entry %d", b.Start)
			}
			line += fmt.Sprintf(", %s %q", b.Outcome, b.Text)
		case *log.End:
			line += fmt.Sprintf(" %s %s", b.Result, b.Cause)
		}
		out = append(out, line)
	}
	return out
}

func TestOneTaskOnThreeDoors(t *testing.T) {
	want := []string{
		`start`,
		`user "Look at both."`,
		`model_start`,
		`assistant tools text "I look at both files." call read {"path": "a.txt"} call list {}`,
		`tool_start of call 1, read read`,
		`tool_end of entry 5, ok "hello"`,
		`tool_start of call 2, list read`,
		`tool_end of entry 7, error "no such folder"`,
		`model_start`,
		`assistant done text "It is done."`,
	}
	for _, c := range []struct {
		name     string
		fixtures [2]string
		door     func(base, key string) door.Door
	}{
		{"anthropic_messages", [2]string{"two_calls", "done"}, func(b, k string) door.Door { return door.NewMessages(b, k) }},
		{"openai_responses", [2]string{"responses_two_calls", "responses_done"}, func(b, k string) door.Door { return door.NewResponses(b, k) }},
		{"openai_chat", [2]string{"chat_two_calls", "chat_done"}, func(b, k string) door.Door { return door.NewChat(b, k) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			var steps []standin.Step
			for _, name := range c.fixtures {
				stream, err := os.ReadFile("../door/testdata/" + name + ".sse")
				if err != nil {
					t.Fatal(err)
				}
				steps = append(steps, standin.Step{Stream: stream})
			}
			provider := standin.New(steps...)
			server := httptest.NewServer(provider)
			defer server.Close()

			entries := walk(t, c.name, c.door(server.URL, "test-key"))
			if got := neutral(entries); !slices.Equal(got, want) {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if n := provider.Lost(); n != 0 {
				t.Errorf("%d reasoning items were lost", n)
			}
		})
	}
}

// walk does by hand what the loop will do: it asks the model, runs its calls and goes on until no call is left.
func walk(t *testing.T, name string, d door.Door) []log.Entry {
	t.Helper()
	blobs := blobMap{}
	bodies := []log.Body{testStart(t, blobs, name), &log.User{Text: "Look at both."}}
	for call := 1; ; call++ {
		req, _ := build(t, readLog(t, makeLog(t, bodies)), blobs)
		bodies = append(bodies, &log.ModelStart{Call: call})
		a, err := d.Call(t.Context(), req, door.Options{Model: "test-model", MaxTokens: 100}, nil)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, &log.Assistant{Raw: blobs.put(string(a.Raw)), Blocks: a.Blocks, Stop: a.Stop, Usage: a.Usage})
		answer := uint64(len(bodies))
		if a.Stop != log.StopTools {
			return readLog(t, makeLog(t, bodies))
		}
		for i, b := range a.Blocks {
			if b.Type != log.BlockToolCall {
				continue
			}
			start := toolStart(answer, i, b.Call)
			start.Tool, start.Effect = b.Tool, log.EffectRead
			bodies = append(bodies, start)
			end := toolEnd(uint64(len(bodies)), "hello")
			if b.Tool != "read" {
				end.Outcome, end.Text = log.OutcomeError, "no such folder"
			}
			bodies = append(bodies, end)
		}
	}
}

// What was sent stays as it was: on each door, the parts of a request begin with the parts of the one before.
func TestOldPartsStayOnEachDoor(t *testing.T) {
	thinks := func(form string) log.Block { return log.Block{Type: log.BlockThinking, Opaque: []byte(form)} }
	for name, m := range map[string]func(b, k string) door.Door{
		"anthropic_messages": func(b, k string) door.Door { return door.NewMessages(b, k) },
		"openai_responses":   func(b, k string) door.Door { return door.NewResponses(b, k) },
		"openai_chat":        func(b, k string) door.Door { return door.NewChat(b, k) },
	} {
		t.Run(name, func(t *testing.T) {
			var body []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusTeapot)
			}))
			defer server.Close()
			d := m(server.URL, "test-key")

			first := []log.Block{thinks(`{"r":1}`)}
			second := []log.Block{thinks(`{"r":2}`), text("abc")}
			if name == "openai_chat" {
				first, second = nil, second[1:]
			}
			blobs := blobMap{}
			bodies := []log.Body{
				testStart(t, blobs, name),
				&log.User{Text: "One."},
				&log.User{Text: "Two."},
				answer(log.StopLength, first...),
				answer(log.StopLength, second...),
				answer(log.StopLength, text("def")),
				answer(log.StopTools, call("a", "clock")), // 7
				&log.ToolEnd{For: &log.CallRef{Answer: 7}, Outcome: log.OutcomeSkipped},
				&log.User{Text: "Three."},
				&log.User{Text: "Four."},
				answer(log.StopDone, text("ghi")),
				&log.User{Text: "Five."},
			}
			var old []string
			for n := 2; n <= len(bodies); n++ {
				req, _ := build(t, readLog(t, makeLog(t, bodies[:n])), blobs)
				if req.Open > 0 {
					continue
				}
				var refused *door.Error
				if _, err := d.Call(t.Context(), req, door.Options{Model: "m", MaxTokens: 1}, nil); !errors.As(err, &refused) {
					t.Fatal(err)
				}
				now := parts(t, body)
				if len(now) < len(old) || !slices.Equal(now[:len(old)], old) {
					t.Errorf("after entry %d\nold %q\nnew %q", n, old, now)
				}
				old = now
			}
			if len(old) < 11 {
				t.Errorf("only %d parts: %q", len(old), old)
			}
		})
	}
}

// Reasoning that led to nothing in its own answer is never sent, also not once a later answer stands behind it. The
// provider would take the later reasoning for one that was made from something else.
func TestIdleReasoningStaysAway(t *testing.T) {
	item := func(i int, s string) string {
		return fmt.Sprintf("data: {\"type\":\"response.output_item.added\",\"output_index\":%d,\"item\":%s}\n\n"+
			"data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", i, s, i, s)
	}
	stream := func(end string, items ...string) standin.Step {
		var out string
		for i, s := range items {
			out += item(i, s)
		}
		return standin.Step{Stream: []byte(out + "data: " + end + "\n\n")}
	}
	const cut = `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`
	const whole = `{"type":"response.completed","response":{"status":"completed"}}`
	provider := standin.New(
		stream(cut, `{"type":"reasoning","id":"rs_1","encrypted_content":"one"}`),
		stream(whole, `{"type":"reasoning","id":"rs_2","encrypted_content":"two"}`, `{"type":"function_call","call_id":"c","name":"clock","arguments":""}`),
		stream(whole, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done."}]}`),
	)
	server := httptest.NewServer(provider)
	defer server.Close()
	d := door.NewResponses(server.URL, "test-key")
	blobs := blobMap{}
	bodies := []log.Body{testStart(t, blobs, "openai_responses"), &log.User{Text: "Go."}}
	for range 3 {
		req, _ := build(t, readLog(t, makeLog(t, bodies)), blobs)
		a, err := d.Call(t.Context(), req, door.Options{Model: "m", MaxTokens: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, answer(a.Stop, a.Blocks...))
		if a.Stop == log.StopTools {
			if args := a.Blocks[1].Args; args != "{}" {
				t.Errorf("a call without arguments has %q", args)
			}
			bodies = append(bodies, &log.ToolEnd{For: &log.CallRef{Answer: uint64(len(bodies)), Block: 1}, Outcome: log.OutcomeSkipped})
		}
	}
	if n := provider.Lost(); n != 0 {
		t.Errorf("%d reasoning items were lost", n)
	}
	last := string(provider.Requests()[2].Body)
	if strings.Contains(last, "rs_1") || !strings.Contains(last, "rs_2") {
		t.Errorf("got %s", last)
	}
}

// parts cuts a body into the pieces that a provider reads one after the other, without the marks for its cache.
func parts(t *testing.T, body []byte) []string {
	t.Helper()
	var v struct {
		System   []map[string]any `json:"system"`
		Tools    []map[string]any `json:"tools"`
		Input    []map[string]any `json:"input"`
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	var out []string
	add := func(role any, v any) {
		if m, ok := v.(map[string]any); ok {
			delete(m, "cache_control")
		}
		s, err := json.Marshal([]any{role, v}, json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(s))
	}
	for _, m := range slices.Concat(v.Tools, v.System, v.Input) {
		add(nil, m)
	}
	for _, m := range v.Messages {
		if list, ok := m["content"].([]any); ok {
			for _, p := range list {
				add(m["role"], p)
			}
			continue
		}
		add(nil, m)
	}
	return out
}

// The provider's own form of a text or a call goes back only while nothing before it has changed and its id is its own.
func TestTheProvidersOwnForm(t *testing.T) {
	own := func(bl log.Block, form string) log.Block { bl.Opaque = []byte(form); return bl }
	blobs := blobMap{}
	bodies := []log.Body{
		testStart(t, blobs, "openai_responses"),
		&log.User{Text: "Go."},
		answer(log.StopTools, own(text("I go."), "T"), own(call("a", "clock"), "A"), own(call("a", "clock"), "B")),
		&log.ToolEnd{For: &log.CallRef{Answer: 3, Block: 1}, Outcome: log.OutcomeSkipped},
		&log.ToolEnd{For: &log.CallRef{Answer: 3, Block: 2}, Outcome: log.OutcomeSkipped},
	}
	forms := func(bodies []log.Body) string {
		req, _ := build(t, readLog(t, makeLog(t, bodies)), blobs)
		var out []string
		for _, b := range req.Messages[1].Blocks {
			out = append(out, string(b.Opaque))
		}
		return strings.Join(out, ",")
	}
	if got := forms(bodies); got != "T,A," {
		t.Errorf("got %q", got)
	}
	if got := forms(append(bodies, &log.Retry{Reason: "another model served", DropSigned: true})); got != ",," {
		t.Errorf("after a change got %q", got)
	}
}
