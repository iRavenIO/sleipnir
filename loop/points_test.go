package loop

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

type (
	before func(ctx context.Context, tool string) (Say, string, error)
	after  func(ctx context.Context, r PointResult) (string, bool, error)
	ending func(ctx context.Context, answer string) (string, error)
)

func (f before) BeforeTool(ctx context.Context, tool string, _ jsontext.Value) (Say, string, error) {
	return f(ctx, tool)
}
func (f after) AfterTool(ctx context.Context, r PointResult) (string, bool, error) { return f(ctx, r) }
func (f ending) BeforeEnd(ctx context.Context, answer string) (string, error)      { return f(ctx, answer) }

// silent waits until its time is over.
func silent(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (w *world) ends() (out []*log.ToolEnd) {
	for _, e := range w.entries() {
		if end, ok := e.Body.(*log.ToolEnd); ok {
			out = append(out, end)
		}
	}
	return out
}

// goWith takes the run up with points, under a clock of its own.
func (w *world) goWith(points Points, cause string) time.Duration {
	w.t.Helper()
	cfg := w.config(w.disk.Open(0, false))
	cfg.Points, cfg.Now = points, time.Now
	r, err := Resume(w.t.Context(), cfg, ResumeOptions{})
	if errors.Is(err, ErrNoRun) {
		r, err = Start(w.t.Context(), cfg, Create{
			Run: w.id, Model: "small", Door: "anthropic_messages", Task: "Go.", Person: true, Limits: log.Limits{Turns: 50, Minutes: 30, ModelCalls: 300},
		})
	}
	if err != nil {
		w.t.Fatal(err)
	}
	began := time.Now()
	goes(w.t, r, cause)
	return time.Since(began)
}

func TestBeforeATool(t *testing.T) {
	for name, c := range map[string]struct {
		point    before
		verdict  log.Verdict // what the person says, or nothing if nobody may ask them
		decision func(p *policy.Policy)
		runs     int
		text     string
		silent   bool
	}{
		"go": {point: func(context.Context, string) (Say, string, error) { return SayGo, "", nil }, runs: 1},
		"ask and yes": {
			point: func(context.Context, string) (Say, string, error) { return SayAsk, "It is late.", nil }, verdict: log.VerdictYesForRun, runs: 1,
		},
		"ask and no": {
			point: func(context.Context, string) (Say, string, error) { return SayAsk, "It is late.", nil }, verdict: log.VerdictNo, text: textNo,
		},
		"deny":    {point: func(context.Context, string) (Say, string, error) { return SayDeny, "Not at night.", nil }, text: textPointNo + " It says: Not at night."},
		"silence": {point: func(ctx context.Context, _ string) (Say, string, error) { return "", "", silent(ctx) }, text: textPointSilent, silent: true},
		"an error": {
			point: func(context.Context, string) (Say, string, error) { return SayGo, "", errors.New("no") }, text: textPointSilent,
		},
		"a panic":        {point: func(context.Context, string) (Say, string, error) { panic("no") }, text: textPointSilent},
		"another answer": {point: func(context.Context, string) (Say, string, error) { return "maybe", "", nil }, text: textPointSilent},
		"go to what the policy denies": {
			point: func(context.Context, string) (Say, string, error) {
				t.Error("asked about a call that is denied")
				return SayGo, "", nil
			},
			decision: func(p *policy.Policy) { p.Tools.Deny = []string{"send"} }, text: textForbidden,
		},
		"go to what the policy asks for": {
			point:    func(context.Context, string) (Say, string, error) { return SayGo, "", nil },
			decision: func(p *policy.Policy) { p.Tools.Allow = nil }, verdict: log.VerdictNo, text: textNo,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var bench testtools.Bench
				send := bench.New("send", log.EffectOnce, nil)
				w := asking(t, []fake.Step{letters(1), done}, func(w *world, _ int, ask log.Ask) {
					if c.verdict == "" {
						t.Errorf("the person was asked: %s", ask.Touches)
					}
					if c.point != nil && strings.HasPrefix(name, "ask") && !strings.HasPrefix(ask.Touches, touchPoint+" It says: It is late.\n") {
						t.Errorf("the person reads %q", ask.Touches)
					}
					w.reply(ask.Ask, c.verdict, "")
				}, send)
				w.policy = allowing(send)
				if c.decision != nil {
					c.decision(&w.policy)
				}
				took := w.goWith(Points{BeforeTool: c.point}, CauseDone)
				end := w.ends()[0]
				if send.Runs() != c.runs || c.text != "" && (end.Outcome != log.OutcomeDenied || end.Text != c.text) {
					t.Errorf("%d runs, %+v", send.Runs(), end)
				}
				if c.silent != (took >= PointTimeout) {
					t.Errorf("it took %s", took)
				}
			})
		})
	}
}

// A yes for the whole run does not hold where the point wants a question.
func TestAPointAsksAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		asked := 0
		w := asking(t, []fake.Step{letters(2), done}, func(w *world, _ int, ask log.Ask) {
			asked++
			w.reply(ask.Ask, log.VerdictYesForRun, "")
		}, send)
		w.policy = allowing(send)
		w.goWith(Points{BeforeTool: before(func(context.Context, string) (Say, string, error) { return SayAsk, "", nil })}, CauseDone)
		if asked != 2 || send.Runs() != 2 {
			t.Errorf("asked %d times, %d runs", asked, send.Runs())
		}
	})
}

func TestAfterATool(t *testing.T) {
	failed := &tool.Failed{Text: "a secret error"}
	for name, c := range map[string]struct {
		point   after
		fails   bool
		text    string
		changed log.Changed
	}{
		"keep":    {point: func(context.Context, PointResult) (string, bool, error) { return "other", false, nil }, text: "a secret"},
		"replace": {point: func(context.Context, PointResult) (string, bool, error) { return "masked", true, nil }, text: "masked", changed: log.ChangedReplaced},
		"replace by nothing": {
			point: func(context.Context, PointResult) (string, bool, error) { return "", true, nil }, changed: log.ChangedReplaced,
		},
		"replace an error": {
			point: func(context.Context, PointResult) (string, bool, error) { return "masked", true, nil }, fails: true, text: "masked", changed: log.ChangedReplaced,
		},
		"silence": {point: func(ctx context.Context, _ PointResult) (string, bool, error) { return "x", true, silent(ctx) }, text: textNotPassed, changed: log.ChangedWithheld},
		"a panic": {point: func(context.Context, PointResult) (string, bool, error) { panic("no") }, text: textNotPassed, changed: log.ChangedWithheld},
	} {
		for _, inner := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var bench testtools.Bench
					send := bench.New("send", log.EffectOnce, func(context.Context, int, tool.Call) (tool.Result, error) {
						if c.fails {
							return tool.Result{}, failed
						}
						return tool.Result{Text: "a secret"}, nil
					})
					script := []fake.Step{letters(1), done}
					if inner {
						script = oneRecipe
					}
					w := newWorld(t, script, send, newRecipe([2]string{"send", `{"n":1}`}))
					w.goWith(Points{AfterTool: after(func(ctx context.Context, r PointResult) (string, bool, error) {
						if r.Tool != "send" {
							return "", false, nil
						}
						return c.point(ctx, r)
					})}, CauseDone)
					want := log.OutcomeOK
					if c.fails {
						want = log.OutcomeError
					}
					if end := w.ends()[0]; send.Runs() != 1 || end.Outcome != want || end.Text != c.text || end.Changed != c.changed {
						t.Errorf("inner %v: %d runs, %+v", inner, send.Runs(), end)
					}
					if name != "keep" && slices.ContainsFunc(w.entries(), func(e log.Entry) bool {
						end, ok := e.Body.(*log.ToolEnd)
						return ok && strings.Contains(end.Text, "secret")
					}) {
						t.Error("the log holds the text that was taken out")
					}
				})
			})
		}
	}
}

func TestBeforeTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		words := []fake.Step{}
		for range 9 {
			words = append(words, say(log.StopDone, text("I am done.")))
		}
		w := newWorld(t, words)
		asked := 0
		more := ending(func(_ context.Context, answer string) (string, error) {
			if asked++; answer != "I am done." {
				t.Errorf("the answer is %q", answer)
			}
			return "Run the tests.", nil
		})
		// A fourth time nobody asks, until the person says something.
		w.goWith(Points{BeforeEnd: more}, CauseDone)
		if n := strings.Count(all(w.request()), goOnHead+"\nRun the tests."); asked != 3 || n != 3 || len(w.model.Calls()) != 4 {
			t.Errorf("asked %d times, %d messages, %d calls", asked, n, len(w.model.Calls()))
		}
		w.send("Go on.")
		w.goWith(Points{BeforeEnd: more}, CauseDone)
		if asked != 6 {
			t.Errorf("asked %d times", asked)
		}
		w.send("Go on.")
		took := w.goWith(Points{BeforeEnd: ending(func(ctx context.Context, _ string) (string, error) { return "x", silent(ctx) })}, CauseDone)
		entries := w.entries()
		if last, ok := entries[len(entries)-2].Body.(*log.GoOn); !ok || !last.NoAnswer || took < PointTimeout {
			t.Errorf("after %s: %+v", took, entries[len(entries)-2].Body)
		}
	})
	w := newWorld(t, []fake.Step{done, done})
	w.goWith(Points{BeforeEnd: ending(func(context.Context, string) (string, error) { return " ", nil })}, CauseDone)
	if w.kinds(log.KindGoOn) != 0 || w.kinds(log.KindAssistant) != 1 {
		t.Error("an end was no end")
	}
}

func TestThePointsKeepTheLimits(t *testing.T) {
	w := newWorld(t, []fake.Step{done, done, done, done})
	cfg := w.config(w.disk.Open(0, false))
	cfg.Points.BeforeEnd = ending(func(context.Context, string) (string, error) { return "More.", nil })
	r := must[*Run](t)(Start(t.Context(), cfg, Create{
		Run: w.id, Model: "small", Door: "anthropic_messages", Task: "Go.", Limits: log.Limits{Turns: 2, Minutes: 30, ModelCalls: 300},
	}))
	goes(t, r, CauseTurns)
	if n := len(w.model.Calls()); n != 2 {
		t.Errorf("%d calls", n)
	}
}
