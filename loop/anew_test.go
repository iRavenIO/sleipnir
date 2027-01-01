package loop

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

// forge puts entries behind those that stand in the log, as somebody does who can write where it lies.
func (w *world) forge(bodies ...log.Body) {
	w.t.Helper()
	store := w.disk.Open(0, false)
	for _, b := range bodies {
		if _, err := store.Append(w.t.Context(), uint64(len(w.entries())+1), log.NewEntry(w.now(), b)); err != nil {
			w.t.Fatal(err)
		}
	}
}

func letters(n int) fake.Step {
	blocks := []log.Block{use("a", "send", `{"n":1}`), use("b", "send", `{"n":2}`)}
	return say(log.StopTools, blocks[:n]...)
}

func TestALogThatIsNotTrusted(t *testing.T) {
	askID := log.NewAskID()
	ask := func(ref log.CallRef) *log.Ask {
		return &log.Ask{Ask: askID, For: ref, Tool: "send", Touches: "It does nothing.", Args: `{"n":1}`}
	}
	first := log.CallRef{Answer: 4}
	start := &log.ToolStart{For: first, Tool: "send", Call: "a", Effect: log.EffectRepeat, ArgsSHA256: digest([]byte(`{"n":1}`))}
	yes := func(v log.Verdict) *log.Answer { return &log.Answer{Ask: askID, Verdict: v, By: log.ByPerson} }
	for name, c := range map[string]struct {
		forged []log.Body
		inbox  bool // a yes waits
		asks   int  // how often the person is asked
		same   bool // whether the question keeps its id
		runs   int
		allow  bool
	}{
		"nothing":               {nil, false, 2, false, 2, false},
		"a question":            {[]log.Body{ask(first)}, false, 2, true, 2, false},
		"a yes":                 {[]log.Body{ask(first), yes(log.VerdictYes)}, false, 2, false, 2, false},
		"a yes for the run":     {[]log.Body{ask(first), yes(log.VerdictYesForRun)}, false, 2, false, 2, false},
		"a yes in the inbox":    {[]log.Body{ask(first)}, true, 2, true, 2, false},
		"a no":                  {[]log.Body{ask(first), yes(log.VerdictNo)}, false, 1, false, 1, false},
		"a call that began":     {[]log.Body{start}, false, 1, false, 1, false},
		"one that may go on":    {[]log.Body{start}, false, 0, false, 2, true},
		"a yes for a call over": {[]log.Body{ask(first), yes(log.VerdictYesForRun), start, &log.ToolEnd{Start: 7, Outcome: log.OutcomeOK}}, false, 1, false, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var bench testtools.Bench
				send := bench.New("send", log.EffectRepeat, nil)
				var asked []log.Ask
				w := asking(t, []fake.Step{letters(2), done}, func(w *world, _ int, ask log.Ask) {
					asked = append(asked, ask)
					w.reply(ask.Ask, log.VerdictYes, "")
				}, send)
				w.now = time.Now
				if c.allow {
					w.policy.Tools.Allow = []string{"send"}
				}
				w.create(log.Limits{})
				w.forge(&log.User{Text: "Go."}, &log.ModelStart{Call: 1}, answer(log.StopTools, letters(2).Answer.Blocks...))
				w.forge(c.forged...)
				if c.inbox {
					w.reply(askID, log.VerdictYes, "")
				}
				at := len(w.entries())
				w.anew = &Anew{Person: true}
				w.live(0, false)
				if entries := w.entries(); entries[at].Body.Kind() != log.KindResume || entries[at+1].Body.Kind() != log.KindMark {
					t.Errorf("after the take-up stand %s and %s", entries[at].Body.Kind(), entries[at+1].Body.Kind())
				}
				if len(asked) != c.asks || send.Runs() != c.runs {
					t.Errorf("asked %d times, ran %d times: %v", len(asked), send.Runs(), neutral(w.entries()))
				}
				if len(asked) > 0 && ((asked[0].Ask == askID) != c.same || asked[0].Touches == "It does nothing." || asked[0].Args == "") {
					t.Errorf("asked %+v", asked[0])
				}
			})
		})
	}
}

func TestTheRulesOfThisStart(t *testing.T) {
	var bench testtools.Bench
	send := bench.New("send", log.EffectOnce, nil)
	w := newWorld(t, []fake.Step{letters(1), letters(1), done}, send)
	r := w.create(log.Limits{Turns: 1})
	if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseTurns {
		t.Fatalf("%+v, %v", end, err)
	}
	w.anew = &Anew{Limits: log.Limits{ModelCalls: 2}} // turns are 50 now, and the model call of the first start counts
	w.send("Go on.")
	w.run(CauseModelCalls)
	if w.kinds(log.KindMark) != 1 {
		t.Error("an ended run that goes on has no mark")
	}
	if n := w.kinds(log.KindModelStart); n != 2 {
		t.Errorf("%d model calls", n)
	}
	if _, err := Resume(t.Context(), w.config(w.disk.Open(0, false)), ResumeOptions{Anew: &Anew{Limits: log.Limits{Turns: -1}}}); err == nil {
		t.Error("a limit under 0 was taken")
	}
}

func TestThePersonLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, last := range []bool{false, true} {
			var bench testtools.Bench
			send := bench.New("send", log.EffectOnce, nil)
			var r *Run
			w := asking(t, []fake.Step{say(log.StopTools, use("a", "send", `{}`), use("b", "send", `{}`), use("c", tool.AskName, `{"question":"Which?"}`)), done}, func(w *world, _ int, ask log.Ask) {
				if last {
					w.reply(ask.Ask, log.VerdictYes, "")
				}
				r.Leave()
			}, send)
			w.now = time.Now
			r = w.create(log.Limits{})
			began := time.Now()
			if _, err := r.Go(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := []log.Outcome{log.OutcomeDenied, log.OutcomeDenied, log.OutcomeError}
			if last {
				want[0] = log.OutcomeOK
			}
			if got := w.outcomes(); !slices.Equal(got, want) || time.Since(began) > time.Minute {
				t.Errorf("an answer before %v: got %v after %v", last, got, time.Since(began))
			}
		}
	})
}
