package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop/crashtest"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

const sumForm = `{"type":"object","properties":{"sum":{"type":"integer"}},"required":["sum"],"additionalProperties":false}`

// lives begins the run or takes it up, and lets it go on. It says whether the store died.
func (w *world) lives(c Create, at int, kept bool) bool {
	w.t.Helper()
	store := w.disk.Open(at, kept)
	r, err := Resume(w.t.Context(), w.config(store), ResumeOptions{})
	if errors.Is(err, ErrNoRun) {
		r, err = Start(w.t.Context(), w.config(store), c)
	}
	if err == nil {
		_, err = r.Go(w.t.Context())
	}
	if store.Dead() != errors.Is(err, crashtest.ErrDead) || err != nil && !store.Dead() {
		w.t.Fatalf("write %d: %v", at, err)
	}
	return store.Dead()
}

func (w *world) inForm(only, holds bool) Create {
	return Create{Run: w.id, Model: "small", Door: "anthropic_messages", Task: "Go.", Form: []byte(sumForm), OnlyForm: only, HoldsSchema: holds}
}

// ended gives the end of the run and the value it names.
func (w *world) ended() (*log.End, string) {
	w.t.Helper()
	entries := w.entries()
	end, ok := entries[len(entries)-1].Body.(*log.End)
	if !ok {
		w.t.Fatalf("the run has not ended: %s", entries[len(entries)-1].Body.Kind())
	}
	if end.Value == "" {
		return end, ""
	}
	value, err := w.disk.Open(0, false).GetBlob(w.t.Context(), end.Value, 0, -1)
	if err != nil {
		w.t.Fatal(err)
	}
	return end, string(value)
}

// told gives what the model read of the results of tools and of the program.
func (w *world) told() string {
	var out strings.Builder
	for _, m := range w.request().Messages {
		for _, b := range m.Blocks {
			out.WriteString(b.Text + "\n")
		}
	}
	return out.String()
}

func TestTheWaysOutOfARunWithAForm(t *testing.T) {
	in := func(args string) fake.Step { return say(log.StopTools, use("a", "hand_in", args)) }
	no := say(log.StopTools, use("a", "cannot", `{"reason":"There is no file.","missing":["the file"]}`))
	for _, c := range []struct {
		name           string
		script         []fake.Step
		cause, outcome string
		value          string
		tries          int
	}{
		{"at once", []fake.Step{in(`{"sum":3}`)}, CauseDone, "form", `{"sum":3}`, 1},
		{"at the third try", []fake.Step{in(`{"sum":"3"}`), in(`{}`), in(`{"sum":3}`)}, CauseDone, "form", `{"sum":3}`, 3},
		{"never", []fake.Step{in(`{"sum":"3"}`), in(`{}`), in(`{"sum":3,"more":1}`), done}, CauseFormNotMet, "", "", 3},
		{"an answer is a try", []fake.Step{done, in(`{"sum":3}`)}, CauseDone, "form", `{"sum":3}`, 2},
		{"only answers", []fake.Step{done, done, done, done}, CauseFormNotMet, "", "", 3},
		{"it cannot", []fake.Step{in(`{}`), no}, CauseDone, "cannot", `{"reason":"There is no file.","missing":["the file"]}`, 1},
	} {
		for _, kept := range []bool{false, true} {
			for k, died := 1, true; died; k++ {
				w := newWorld(t, c.script)
				died = w.lives(w.inForm(false, false), k, kept)
				w.lives(w.inForm(false, false), 0, false)
				end, value := w.ended()
				if end.Cause != c.cause || end.Result != ends[c.cause].Result || end.Outcome != c.outcome || value != c.value || end.Tries != c.tries {
					t.Fatalf("%s, write %d, kept %v: %+v with %s", c.name, k, kept, end, value)
				}
			}
		}
	}
	w := newWorld(t, []fake.Step{in(`{"sum":"3"}`), in(`{}`), in(`{"sum":3}`)})
	w.lives(w.inForm(false, false), 0, false)
	if text := w.told(); !strings.Contains(text, "/sum: got string, want integer") || !strings.Contains(text, "missing property 'sum'") {
		t.Errorf("the model read\n%s", text)
	}
}

// Whatever write kills the program, what stands beside the hand-in never runs.
func TestNothingRunsBesideTheWayOut(t *testing.T) {
	for _, c := range []struct {
		first string
		sent  int
	}{{`{"sum":3}`, 0}, {`{"sum":"3"}`, 0}} {
		for _, kept := range []bool{false, true} {
			for k, died := 1, true; died; k++ {
				var bench testtools.Bench
				send := bench.New("send", log.EffectOnce, nil)
				w := newWorld(t, []fake.Step{
					say(log.StopTools, use("a", "send", `{"n":1}`), use("b", "hand_in", c.first), use("c", "send", `{"n":2}`), use("d", "cannot", `{"reason":"x","missing":[]}`)),
					say(log.StopTools, use("e", "hand_in", `{"sum":3}`)),
				}, send)
				died = w.lives(w.inForm(false, false), k, kept)
				w.lives(w.inForm(false, false), 0, false)
				end, value := w.ended()
				if send.Runs() != c.sent || end.Outcome != "form" || value != `{"sum":3}` {
					t.Fatalf("write %d, kept %v: %d sent, %+v with %s", k, kept, send.Runs(), end, value)
				}
				skipped := 0
				for _, e := range w.entries() {
					if b, ok := e.Body.(*log.ToolEnd); ok && b.Outcome == log.OutcomeSkipped {
						skipped++
					}
				}
				if skipped != 3 {
					t.Fatalf("write %d, kept %v: %d calls were skipped", k, kept, skipped)
				}
			}
		}
	}
}

// The same run gives the same form, whether the model calls hand_in or the provider holds the schema.
func TestTheProviderHoldsTheSchema(t *testing.T) {
	for _, holds := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			w := newWorld(t, nil)
			values, asked := []string{`{"sum":"3"}`, `{"sum":3}`}, 0
			w.model = fake.NewFunc(func(req *door.Request) fake.Step {
				asked = 0
				for _, m := range req.Messages {
					if m.Role == door.RoleAssistant {
						asked++
					}
				}
				names := []string{}
				for _, x := range req.Tools {
					names = append(names, x.Name)
				}
				if holds {
					if string(req.Form) != sumForm || !slices.Equal(names, []string{"cannot"}) {
						t.Errorf("the request has the form %s and the tools %v", req.Form, names)
					}
					return say(log.StopDone, text(values[asked]))
				}
				if req.Form != nil || !slices.Equal(names, []string{"hand_in", "cannot"}) {
					t.Errorf("the request has the form %s and the tools %v", req.Form, names)
				}
				return say(log.StopTools, use("a", "hand_in", values[asked]))
			})
			died = w.lives(w.inForm(true, holds), k, false)
			w.lives(w.inForm(true, holds), 0, false)
			if end, value := w.ended(); end.Cause != CauseDone || end.Outcome != "form" || value != `{"sum":3}` || end.Tries != 2 {
				t.Fatalf("holds %v, write %d: %+v with %s", holds, k, end, value)
			}
			if !strings.Contains(w.told(), "/sum: got string, want integer") {
				t.Errorf("holds %v, write %d: the model did not read its mistake", holds, k)
			}
		}
	}
	// A model that holds the schema can still say that it cannot.
	w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "cannot", `{"reason":"x","missing":[]}`))})
	w.lives(w.inForm(true, true), 0, false)
	if end, _ := w.ended(); end.Outcome != "cannot" {
		t.Errorf("got %+v", end)
	}
}

func TestARunWithOnlyAForm(t *testing.T) {
	var bench testtools.Bench
	send := bench.New("send", log.EffectOnce, nil)
	w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "send", `{}`)), say(log.StopTools, use("b", "ask", `{"question":"?"}`)),
		say(log.StopTools, use("c", "hand_in", `{"sum":3}`))}, send)
	c := w.inForm(true, false)
	c.Facts = []byte(`{"a":1}`)
	w.lives(c, 0, false)
	if end, _ := w.ended(); send.Runs() != 0 || end.Outcome != "form" {
		t.Errorf("%d sent, %+v", send.Runs(), end)
	}
	if start := w.entries()[0].Body.(*log.Start); !start.OnlyForm || !start.Marked || len(start.Tools) != 2 || start.Facts == "" {
		t.Errorf("the run began with %+v", start)
	}
	text := w.told()
	if at, task := strings.Index(text, factsHead+"\n"+`{"a":1}`), strings.Index(text, "Go."); at < 0 || task < at {
		t.Errorf("the facts do not stand before the task:\n%s", text)
	}
	if _, err := Start(t.Context(), newWorld(t, nil).config(w.disk.Open(0, false)), Create{Run: log.NewRunID(), Model: "small", Door: "openai_chat", Task: "Go.", OnlyForm: true}); err == nil {
		t.Error("a run with only a form, and none, was taken")
	}
}

// A run that a limit ends has no form, and not half of one.
func TestALimitBeforeTheForm(t *testing.T) {
	look := (&testtools.Bench{}).New("look", log.EffectRead, func(context.Context, int, tool.Call) (tool.Result, error) { return tool.Result{}, nil })
	w := newWorld(t, nil, look)
	w.model = countingModel(log.StopTools, func(n int) []log.Block { return []log.Block{use("a", "look", fmt.Sprintf(`{"n":%d}`, n))} })
	c := w.inForm(false, false)
	c.Limits = log.Limits{Turns: 2}
	w.lives(c, 0, false)
	if end, value := w.ended(); end.Cause != CauseTurns || end.Outcome != "" || value != "" {
		t.Errorf("got %+v with %s", end, value)
	}
	// A message opens a run that has handed in, and then it has to hand in again.
	w = newWorld(t, []fake.Step{say(log.StopTools, use("a", "hand_in", `{"sum":1}`)), say(log.StopTools, use("b", "hand_in", `{"sum":2}`))})
	w.lives(w.inForm(false, false), 0, false)
	w.send("Once more.")
	w.lives(w.inForm(false, false), 0, false)
	if end, value := w.ended(); value != `{"sum":2}` || end.Tries != 1 {
		t.Errorf("got %+v with %s", end, value)
	}
}
