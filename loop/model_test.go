package loop

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/door/standin"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

func (w *world) put(body log.Body) {
	w.t.Helper()
	data, err := log.MarshalItem(body)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.disk.Open(0, false).PutItem(w.t.Context(), log.NewItemID(), data); err != nil {
		w.t.Fatal(err)
	}
}

// changes gives the entries of the kind model.
func (w *world) changes() (out []*log.Model) {
	for _, e := range w.entries() {
		if m, ok := e.Body.(*log.Model); ok {
			out = append(out, m)
		}
	}
	return out
}

// A run goes from each door to each other one and back. Each change is asked for while a tool runs.
func TestAnotherModelAtAnotherDoor(t *testing.T) {
	fixtures := map[string][2]string{
		"anthropic_messages": {"thinking", "done"},
		"openai_responses":   {"responses_two_calls", "responses_done"},
		"openai_chat":        {"chat_two_calls", "chat_done"},
	}
	// How what a provider has signed looks in a request.
	signed := []string{`"type":"thinking"`, `"type":"redacted_thinking"`, `"type":"reasoning"`}
	isSigned := func(body []byte) bool {
		for _, s := range signed {
			if strings.Contains(strings.ReplaceAll(string(body), " ", ""), s) {
				return true
			}
		}
		return false
	}
	for from, a := range fixtures {
		for to, b := range fixtures {
			if from == to {
				continue
			}
			t.Run(from+" and "+to, func(t *testing.T) {
				var steps []standin.Step
				for _, name := range []string{a[0], b[0], a[0], a[1]} {
					stream, err := os.ReadFile("../door/testdata/" + name + ".sse")
					if err != nil {
						t.Fatal(err)
					}
					steps = append(steps, standin.Step{Stream: stream})
				}
				provider := standin.New(steps...)
				server := httptest.NewServer(provider)
				defer server.Close()

				var bench testtools.Bench
				var w *world
				read := bench.New("read", log.EffectRead, func(_ context.Context, n int, _ tool.Call) (tool.Result, error) {
					switch len(provider.Requests()) {
					case 1:
						w.put(&log.Model{Model: "m", Door: to})
					case 2:
						w.put(&log.Model{Model: "small", Door: from})
					}
					return tool.Result{Text: "hello"}, nil
				})
				w = newWorld(t, nil, read, bench.New("list", log.EffectRead, nil))
				cfg := w.config(w.disk.Open(0, false))
				cfg.Doors = func(name string) (door.Door, error) {
					switch name {
					case "anthropic_messages":
						return door.NewMessages(server.URL, "test-key"), nil
					case "openai_responses":
						return door.NewResponses(server.URL, "test-key"), nil
					}
					return door.NewChat(server.URL, "test-key"), nil
				}
				cfg.Door = must[door.Door](t)(cfg.Doors(from))
				r := must[*Run](t)(Start(t.Context(), cfg, Create{
					Run: w.id, Model: "small", Door: from, Task: "Go.", Person: true, Limits: log.Limits{Turns: 50, Minutes: 30, ModelCalls: 300},
				}))
				goes(t, r, CauseDone)

				changes := w.changes()
				if len(changes) != 2 || changes[0].Door != to || changes[1].Door != from || changes[0].Ignored || changes[0].Tokens == 0 {
					t.Fatalf("changes %+v", changes)
				}
				requests := provider.Requests()
				if len(requests) != 4 {
					t.Fatalf("%d requests", len(requests))
				}
				for i, want := range []string{"small", "m", "small", "small"} {
					body := string(requests[i].Body)
					if !strings.Contains(body, `"model":"`+want+`"`) || strings.Count(body, "hello") < i {
						t.Errorf("request %d: %s", i+1, body)
					}
				}
				if isSigned(requests[1].Body) || isSigned(requests[2].Body) {
					t.Error("a request after a change holds what the provider before it has signed")
				}
				if from != "openai_chat" && !isSigned(requests[3].Body) {
					t.Error("the thinking since the change is gone")
				}
			})
		}
	}
}

func TestACrashAtEachWriteOfAChange(t *testing.T) {
	for _, kept := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			w := newWorld(t, []fake.Step{done, done})
			w.run(CauseDone)
			w.put(&log.Model{Model: "m"})
			w.send("Go on.")
			died = w.live(k, kept)
			w.live(0, false)
			if n := len(w.changes()); n != 1 {
				t.Fatalf("write %d: %d changes", k, n)
			}
			calls := w.model.Calls()
			if calls[0].Options.Model != "small" || calls[len(calls)-1].Options.Model != "m" {
				t.Errorf("write %d: %+v", k, calls[len(calls)-1].Options)
			}
		}
	}
}

func TestAChangeThatMayNotBe(t *testing.T) {
	for name, to := range map[string]*log.Model{
		"a model that the policy does not name": {Model: "large"},
		"a door that the program does not have": {Model: "m", Door: "openai_chat"},
		"a window that is too small":            {Model: "m", Window: MinWindow - 1},
	} {
		w := newWorld(t, []fake.Step{done, done})
		w.run(CauseDone)
		w.put(to)
		w.send("Go on.")
		cfg, reports := w.config(w.disk.Open(0, false)), 0
		cfg.Report = func(string) { reports++ }
		goes(t, must[*Run](t)(Resume(t.Context(), cfg, ResumeOptions{})), CauseDone)
		changes, calls := w.changes(), w.model.Calls()
		if len(changes) != 1 || !changes[0].Ignored || reports != 1 || calls[1].Options.Model != "small" {
			t.Errorf("%s: %+v, %d reports, %+v", name, changes, reports, calls[1].Options)
		}
	}
}

func TestAChangeWhileTheRunHasEnded(t *testing.T) {
	w := newWorld(t, []fake.Step{done, done, done})
	w.run(CauseDone)
	w.put(&log.Model{Model: "m"})
	w.run(CauseDone)
	if n := len(w.changes()); n != 0 {
		t.Fatalf("%d changes before a message came", n)
	}
	w.send("Go on.")
	w.run(CauseDone)
	// What the run has already is no change.
	w.put(&log.Model{Model: "m"})
	w.send("Go on.")
	w.run(CauseDone)
	if calls := w.model.Calls(); len(w.changes()) != 1 || len(calls) != 3 || calls[1].Options.Model != "m" || calls[2].Options.Model != "m" {
		t.Errorf("%d changes, %+v", len(w.changes()), calls)
	}
}

// The talk does not fit into the window of the new model, which makes it shorter before it goes on.
func TestAChangeToASmallerWindow(t *testing.T) {
	w, send := longTalk(t, summarised)
	talk := strings.Repeat("words ", 12_000)
	w.policy.Model.Allow = []string{"small", "tiny"}
	r := must[*Run](t)(Start(t.Context(), w.config(w.disk.Open(0, false)), Create{
		Run: w.id, Model: "small", Door: "anthropic_messages", Task: "Send six letters.", Person: true, Window: 200_000,
	}))
	goes(t, r, CauseDone)
	w.send("Here is a text. " + talk)
	w.run(CauseDone)
	if w.kinds(log.KindCompact) != 0 || send.Runs() != 6 {
		t.Fatalf("%d compactions, %d letters", w.kinds(log.KindCompact), send.Runs())
	}
	w.put(&log.Model{Model: "tiny", Window: MinWindow})
	w.send("Go on.")
	w.run(CauseDone)
	if n := w.kinds(log.KindCompact); n != 1 {
		t.Errorf("%d compactions", n)
	}
	calls := w.model.Calls()
	for _, c := range calls[len(calls)-2:] {
		if c.Options.Model != "tiny" || !asksSummary(&c.Request) && tokens(&c.Request, nil) > MinWindow-minReserve {
			t.Errorf("%s was asked with %d tokens", c.Options.Model, tokens(&c.Request, nil))
		}
	}
}

func TestIdsOfAnotherProvider(t *testing.T) {
	blobs := blobMap{}
	bodies := []log.Body{
		testStart(t, blobs, "openai_chat"), &log.User{Text: "Go."},
		answer(log.StopTools, use("functions.read:0", "read", `{}`)),
		&log.ToolEnd{For: &log.CallRef{Answer: 3}, Outcome: log.OutcomeSkipped, Text: "no"},
	}
	ids := func(bodies []log.Body) (out []string) {
		req, _ := build(t, readLog(t, makeLog(t, bodies)), blobs)
		for _, m := range req.Messages {
			for _, b := range m.Blocks {
				if b.Call != "" {
					out = append(out, b.Call)
				}
			}
		}
		return out
	}
	if got := strings.Join(ids(bodies), " "); got != "functions.read:0 functions.read:0" {
		t.Errorf("without a change: %s", got)
	}
	if got := strings.Join(ids(append(bodies, &log.Model{Model: "n", Door: "anthropic_messages"})), " "); got != "call_3_0 call_3_0" {
		t.Errorf("after a change: %s", got)
	}
}
