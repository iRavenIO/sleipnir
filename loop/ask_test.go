package loop

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

// reply puts answers into the inbox, as the place where the run lives does.
func (w *world) reply(ask string, v log.Verdict, words string) {
	w.t.Helper()
	item := must[[]byte](w.t)(log.MarshalItem(&log.Answer{Ask: ask, Verdict: v, By: log.ByPerson, Words: words}))
	if err := w.disk.Open(0, false).PutItem(w.t.Context(), log.NewItemID(), item); err != nil {
		w.t.Fatal(err)
	}
}

// asking is a world in which each tool has to be asked for. answer hears each question with its number.
func asking(t *testing.T, script []fake.Step, answer func(w *world, n int, ask log.Ask), tools ...tool.Tool) *world {
	w := newWorld(t, script, tools...)
	w.policy.Tools = policy.Tools{}
	n := 0
	w.asker = func(ask log.Ask, _ time.Time) {
		n++
		if answer != nil {
			answer(w, n, ask)
		}
	}
	return w
}

func (w *world) answers() []*log.Answer {
	var out []*log.Answer
	for _, e := range w.entries() {
		if a, ok := e.Body.(*log.Answer); ok {
			out = append(out, a)
		}
	}
	return out
}

func (w *world) outcomes() []log.Outcome {
	var out []log.Outcome
	for _, e := range w.entries() {
		if end, ok := e.Body.(*log.ToolEnd); ok {
			out = append(out, end.Outcome)
		}
	}
	return out
}

// run lets the run go on in a bubble of its own, in which waiting costs no time.
func (w *world) run(cause string) {
	w.t.Helper()
	goes(w.t, must[*Run](w.t)(w.takeUp(w.disk.Open(0, false))), cause)
}

func sends(n int) []fake.Step {
	steps := []fake.Step{}
	for i := range n {
		steps = append(steps, say(log.StopTools, use("a", "send", fmt.Sprintf(`{"n":%d}`, i+1))))
	}
	return append(steps, done)
}

func TestWhatThePersonSays(t *testing.T) {
	for name, c := range map[string]struct {
		verdict   log.Verdict
		words     string
		asks, ran int
		told      string
	}{
		"yes":              {log.VerdictYes, "", 3, 3, `{"n":1}`},
		"yes for this run": {log.VerdictYesForRun, "", 1, 3, `{"n":1}`},
		"no":               {log.VerdictNo, "", 3, 0, textNo},
		"no with words":    {log.VerdictNo, "Ask Ada first.", 3, 0, textNo + " The person says: Ask Ada first."},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var bench testtools.Bench
				send := bench.New("send", log.EffectOnce, nil)
				w := asking(t, sends(3), func(w *world, _ int, ask log.Ask) {
					if ask.Tool != "send" || !strings.HasPrefix(ask.Args, `{"n":`) || ask.Touches != "It calls the tool send, which can change something." {
						t.Errorf("the question is %+v", ask)
					}
					w.reply(ask.Ask, c.verdict, c.words)
				}, send)
				w.run(CauseDone)
				if w.kinds(log.KindAsk) != c.asks || send.Runs() != c.ran {
					t.Errorf("%d questions, %d runs", w.kinds(log.KindAsk), send.Runs())
				}
				if c.ran == 0 && (w.kinds(log.KindToolStart) != 0 || !slices.Equal(w.outcomes(), []log.Outcome{log.OutcomeDenied, log.OutcomeDenied, log.OutcomeDenied})) {
					t.Errorf("a denied call: %v", neutral(w.entries()))
				}
				if !strings.Contains(all(w.request()), c.told) {
					t.Errorf("the model is not told %q", c.told)
				}
			})
		})
	}
}

func TestARuleDecidesWithoutAQuestion(t *testing.T) {
	for name, c := range map[string]struct {
		tools  policy.Tools
		person bool
		asks   int
		ran    int
		told   string
	}{
		"allowed":               {policy.Tools{Allow: []string{"send"}}, true, 0, 1, `{"n":1}`},
		"denied":                {policy.Tools{Allow: []string{"send"}, Deny: []string{"send"}}, true, 0, 0, textForbidden},
		"no rule and no person": {policy.Tools{}, false, 0, 0, textForbidden},
		"a question to nobody":  {policy.Tools{Ask: []string{"send"}}, false, 1, 0, textNobody},
	} {
		t.Run(name, func(t *testing.T) {
			var bench testtools.Bench
			send := bench.New("send", log.EffectOnce, nil)
			w := asking(t, sends(1), func(*world, int, log.Ask) { t.Error("the caller was told of a question") }, send)
			w.policy.Tools, w.person = c.tools, c.person
			w.run(CauseDone)
			if w.kinds(log.KindAsk) != c.asks || send.Runs() != c.ran || !strings.Contains(all(w.request()), c.told) {
				t.Errorf("%d questions, %d runs, %v", w.kinds(log.KindAsk), send.Runs(), neutral(w.entries()))
			}
		})
	}
}

func TestTwoAnswersAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		w := asking(t, sends(1), func(w *world, _ int, ask log.Ask) {
			w.reply(log.NewAskID(), log.VerdictYesForRun, "") // nobody asked this
			w.reply(ask.Ask, log.VerdictNo, "")
			w.reply(ask.Ask, log.VerdictYesForRun, "")
		}, send)
		w.run(CauseDone)
		got := w.answers()
		if len(got) != 3 || !got[0].Ignored || got[1].Ignored || got[1].Verdict != log.VerdictNo || !got[2].Ignored || send.Runs() != 0 {
			t.Errorf("%d answers, %d runs, %v", len(got), send.Runs(), neutral(w.entries()))
		}
		if items := must[[]log.Item](t)(w.disk.Open(0, false).Items(t.Context())); len(items) != 0 {
			t.Errorf("%d items still wait", len(items))
		}
	})
}

func TestQuestion21(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send, told := bench.New("send", log.EffectOnce, nil), 0
		w := asking(t, sends(22), func(w *world, _ int, ask log.Ask) {
			told++
			w.reply(ask.Ask, log.VerdictYes, "")
		}, send)
		w.run(CauseDone)
		got := w.answers()
		if len(got) != 22 || told != 20 || send.Runs() != 20 {
			t.Fatalf("%d answers, %d questions, %d runs", len(got), told, send.Runs())
		}
		for i, a := range got {
			if limit := a.By == log.ByLimit && a.Verdict == log.VerdictNo; limit != (i >= 20) {
				t.Errorf("answer %d is %s, by %s", i+1, a.Verdict, a.By)
			}
		}
	})
}

// The time of a question is no running time, and it goes on while no program holds the run.
func TestNobodyAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		w := asking(t, sends(1), nil, send)
		w.now = time.Now
		w.policy.Questions.TimeoutMinutes = 90 // longer than the run may work
		began := time.Now()
		w.run(CauseDone)
		if d := time.Since(began); d != 90*time.Minute {
			t.Errorf("it waited for %v", d)
		}
		if a := w.answers(); len(a) != 1 || a[0].By != log.ByTimeout || send.Runs() != 0 || !strings.Contains(all(w.request()), textTooLate) {
			t.Errorf("got %v", neutral(w.entries()))
		}
		if d := used(w.entries(), time.Now()); d != 0 {
			t.Errorf("%v of running time", d)
		}
	})
}

// stuck takes the run up and leaves it dead while its question is open.
func (w *world) stuck() {
	w.t.Helper()
	asker := w.asker
	defer func() { w.asker = asker }()
	ctx, kill := context.WithCancel(w.t.Context())
	store := w.disk.Open(0, false)
	told := false
	w.asker = func(log.Ask, time.Time) { told = true; kill() }
	r := must[*Run](w.t)(w.takeUp(&dying{store, ctx}))
	if _, err := r.Go(ctx); err == nil || !told {
		w.t.Fatalf("got %v, asked %v", err, told)
	}
}

// dying is a store that writes nothing more once its context has ended.
type dying struct {
	log.Store
	life context.Context
}

func (d *dying) Append(ctx context.Context, next uint64, e log.Entry) (log.Entry, error) {
	if d.life.Err() != nil {
		return log.Entry{}, errors.New("dead")
	}
	return d.Store.Append(ctx, next, e)
}

func TestTakenUpWithAnOpenQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send, told := bench.New("send", log.EffectOnce, nil), 0
		w := asking(t, sends(1), func(w *world, _ int, ask log.Ask) {
			told++
			w.reply(ask.Ask, log.VerdictYes, "")
		}, send)
		// More often than a run may be taken up at one step: it only waited.
		for range maxResumes + 2 {
			w.stuck()
		}
		if send.Runs() != 0 || w.kinds(log.KindAsk) != 1 || w.kinds(log.KindAnswer) != 0 {
			t.Fatalf("got %v", neutral(w.entries()))
		}
		w.run(CauseDone)
		if told != 1 || send.Runs() != 1 || w.kinds(log.KindAsk) != 1 {
			t.Errorf("told %d times, %d runs, %v", told, send.Runs(), neutral(w.entries()))
		}
	})
}

// An answer that came in time counts, also if the program that finds it comes late.
func TestAnAnswerWhileNoProgramRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, answered := range []bool{true, false} {
			var bench testtools.Bench
			send := bench.New("send", log.EffectOnce, nil)
			w := asking(t, sends(1), nil, send)
			w.now = time.Now
			w.stuck()
			if answered {
				w.reply(w.entries()[len(w.entries())-1].Body.(*log.Ask).Ask, log.VerdictYes, "")
			}
			time.Sleep(5 * time.Hour)
			w.run(CauseDone)
			if (send.Runs() == 1) != answered {
				t.Errorf("answered %v: %d runs", answered, send.Runs())
			}
		}
	})
}

func TestACrashAroundAQuestion(t *testing.T) {
	for _, verdict := range []log.Verdict{log.VerdictYes, log.VerdictYesForRun, log.VerdictNo} {
		for _, kept := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, kept %v", verdict, kept), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					for k, died := 1, true; died; k++ {
						var bench testtools.Bench
						send := bench.New("send", log.EffectOnce, nil)
						w := asking(t, []fake.Step{
							say(log.StopTools, use("a", "send", `{"n":1}`), use("b", "ask", `{"question":"Why?"}`), use("c", "send", `{"n":2}`)), done,
						}, func(w *world, _ int, ask log.Ask) { w.reply(ask.Ask, verdict, "So.") }, send)
						died = w.live(k, kept)
						if w.live(0, false) {
							t.Fatal("a store died by itself")
						}
						seen := map[string]bool{}
						for _, c := range send.Calls() {
							if seen[string(c.Args)] || verdict == log.VerdictNo {
								t.Errorf("write %d: %s ran", k, c.Args)
							}
							seen[string(c.Args)] = true
						}
						asks := 3
						if verdict == log.VerdictYesForRun {
							asks = 2
						}
						counted := slices.DeleteFunc(w.answers(), func(a *log.Answer) bool { return a.Ignored })
						if w.kinds(log.KindAsk) != asks || len(counted) != asks || len(open(w.entries())) != 0 || w.kinds(log.KindEnd) != 1 {
							t.Errorf("write %d: %v", k, neutral(w.entries()))
						}
						if text := all(w.request()); !strings.Contains(text, "The person says: So.") {
							t.Errorf("write %d: the model does not know the answer", k)
						}
					}
				})
			})
		}
	}
}

// A stop wins over a yes that waits beside it, and the question is closed with its call.
func TestAStopWhileAQuestionIsOpen(t *testing.T) {
	for _, s := range []log.SignalType{log.SignalStop, log.SignalInterrupt} {
		synctest.Test(t, func(t *testing.T) {
			var bench testtools.Bench
			send := bench.New("send", log.EffectOnce, nil)
			w := asking(t, sends(1), func(w *world, _ int, ask log.Ask) {
				w.reply(ask.Ask, log.VerdictYes, "")
				w.signal(s)
			}, send)
			w.run(CausePerson)
			if send.Runs() != 0 || !slices.Equal(w.outcomes(), []log.Outcome{log.OutcomeSkipped}) || len(open(w.entries())) != 0 {
				t.Errorf("%s: %d runs, %v", s, send.Runs(), neutral(w.entries()))
			}
			for _, a := range w.answers() {
				if !a.Ignored {
					t.Errorf("%s: the yes counts", s)
				}
			}
		})
	}
}

// The computer sleeps while a question is open. The question stays, and the caller hears of it once.
func TestASleepWhileAQuestionIsOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send, told := bench.New("send", log.EffectOnce, nil), 0
		var asleep atomic.Bool
		w := asking(t, sends(1), func(w *world, _ int, ask log.Ask) {
			told++
			asleep.Store(true)
			go func() {
				time.Sleep(time.Minute)
				w.reply(ask.Ask, log.VerdictYes, "")
			}()
		}, send)
		w.now = func() time.Time {
			if asleep.Load() {
				return time.Now().Add(20 * time.Minute)
			}
			return time.Now()
		}
		w.run(CauseDone)
		if told != 1 || send.Runs() != 1 || w.kinds(log.KindAsk) != 1 || used(w.entries(), w.now()) != 0 {
			t.Errorf("told %d times, %d runs, %v", told, send.Runs(), neutral(w.entries()))
		}
	})
}

// Look makes a waiting run see an answer at once.
func TestLookFindsAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		var r *Run
		w := asking(t, sends(1), func(w *world, _ int, ask log.Ask) {
			go func() {
				time.Sleep(time.Second)
				w.reply(ask.Ask, log.VerdictYes, "")
				r.Look()
			}()
		}, send)
		w.now = time.Now
		r = must[*Run](t)(w.start(w.disk.Open(0, false)))
		began := time.Now()
		goes(t, r, CauseDone)
		if d := time.Since(began); d != time.Second || send.Runs() != 1 {
			t.Errorf("after %v, %d runs", d, send.Runs())
		}
	})
}

// While a run asks, nothing else of it is in flight.
func TestAQuestionWaitsForTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		over := false
		look := bench.New("look", log.EffectRead, func(context.Context, int, tool.Call) (tool.Result, error) {
			time.Sleep(3 * time.Second)
			over = true
			return tool.Result{Text: "seen"}, nil
		})
		peek := bench.New("peek", log.EffectRead, nil)
		w := asking(t, []fake.Step{say(log.StopTools, use("a", "look", `{}`), use("b", "peek", `{}`)), done}, func(w *world, _ int, ask log.Ask) {
			if !over {
				t.Error("a call is in flight")
			}
			if ask.Touches != "It calls the tool peek, which changes nothing." {
				t.Errorf("got %q", ask.Touches)
			}
			w.reply(ask.Ask, log.VerdictYes, "")
		}, look, peek)
		w.policy.Tools.Allow = []string{"look"}
		w.run(CauseDone)
		if peek.Runs() != 1 {
			t.Error("the call did not run")
		}
	})
}

func TestTheModelAsksAQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := []fake.Step{
			say(log.StopTools, use("a", "ask", `{"question":"Which folder?"}`), use("b", "ask", `{"question":" "}`), use("c", "ask", `{"q":1}`)), done,
		}
		w := asking(t, script, func(w *world, _ int, ask log.Ask) {
			if ask.Tool != tool.AskName || ask.Touches != "Which folder?" || ask.Args != "" {
				t.Errorf("the question is %+v", ask)
			}
			w.reply(ask.Ask, log.VerdictYesForRun, "The second.")
		})
		w.run(CauseDone)
		got := w.outcomes() // calls side by side end in any order
		if slices.Sort(got); !slices.Equal(got, []log.Outcome{log.OutcomeError, log.OutcomeError, log.OutcomeOK}) || w.kinds(log.KindAsk) != 1 {
			t.Errorf("got %v", neutral(w.entries()))
		}
		if !strings.Contains(all(w.request()), "The person answered yes. The person says: The second.") {
			t.Error("the model does not know the answer")
		}

		// A rule can take the tool away. Without a person it is not offered, and it comes back at once.
		w = asking(t, script, func(*world, int, log.Ask) { t.Error("the caller was told") })
		w.policy.Tools.Deny = []string{"ask"}
		w.run(CauseDone)
		if !slices.Equal(w.outcomes(), []log.Outcome{log.OutcomeDenied, log.OutcomeDenied, log.OutcomeDenied}) {
			t.Errorf("got %v", neutral(w.entries()))
		}
		w = asking(t, script, func(*world, int, log.Ask) { t.Error("the caller was told") })
		w.person = false
		w.run(CauseDone)
		if !strings.Contains(all(w.request()), "Nobody is there who could answer.") {
			t.Errorf("got %v", neutral(w.entries()))
		}
		if slices.ContainsFunc(w.request().Tools, func(d door.Tool) bool { return d.Name == tool.AskName }) {
			t.Error("the tool is offered though nobody is there")
		}
	})
}

// The program that takes a run up brings its policy. What the log allowed does not help against a stricter one.
func TestAStricterPolicyAtATakeUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		w := asking(t, sends(1), nil, send)
		w.stuck()
		w.reply(w.entries()[len(w.entries())-1].Body.(*log.Ask).Ask, log.VerdictYesForRun, "")
		w.policy.Tools.Deny = []string{"send"}
		w.run(CauseDone)
		if send.Runs() != 0 || !strings.Contains(all(w.request()), textForbidden) {
			t.Errorf("%d runs, %v", send.Runs(), neutral(w.entries()))
		}

		// The same for a call that had begun and would run again.
		put := bench.New("put", log.EffectRepeat, nil)
		for k := 1; put.Runs() == 0; k++ {
			w = newWorld(t, []fake.Step{say(log.StopTools, use("a", "put", `{}`)), done}, put)
			w.live(k, false)
		}
		if w.kinds(log.KindToolEnd) != 0 {
			t.Fatal("the call has an end")
		}
		w.policy.Tools.Deny = []string{"put"}
		w.run(CauseDone)
		if put.Runs() != 1 || !slices.Equal(w.outcomes(), []log.Outcome{log.OutcomeUnknown}) {
			t.Errorf("%d runs, %v", put.Runs(), neutral(w.entries()))
		}
	})
}

func TestTheLimitsOfThePolicy(t *testing.T) {
	var bench testtools.Bench
	send := bench.New("send", log.EffectOnce, nil)
	w := newWorld(t, sends(5), send)
	w.policy.Limits = policy.Limits{Turns: 2, ModelCalls: 1000}
	w.run(CauseTurns)
	if l := w.entries()[0].Body.(*log.Start).Limits; l != (log.Limits{Turns: 2, Minutes: 30, ModelCalls: 300}) || send.Runs() != 2 {
		t.Errorf("%+v, %d runs", l, send.Runs())
	}
	w.policy.Limits = policy.Limits{ModelCalls: 2}
	w.send("Go on.")
	w.run(CauseModelCalls)

	w = newWorld(t, sends(1), send)
	w.policy.Model.Allow = []string{"large"}
	w.run(CausePolicy)
	if len(w.model.Calls()) != 0 {
		t.Error("a model was asked that the policy does not allow")
	}
}

// An answer that comes too late decides nothing, and after the end of a run it leaves no entry.
func TestALateAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		var id string
		w := asking(t, sends(2), func(w *world, n int, ask log.Ask) {
			if n == 1 {
				id = ask.Ask // nobody answers
			} else {
				w.reply(id, log.VerdictYesForRun, "")
				w.reply(ask.Ask, log.VerdictNo, "")
			}
		}, send)
		w.now = time.Now
		w.run(CauseDone)
		w.reply(id, log.VerdictYes, "")
		w.run(CauseDone)
		got := w.answers()
		if len(got) != 3 || got[0].By != log.ByTimeout || !got[1].Ignored || got[2].Ignored || send.Runs() != 0 {
			t.Errorf("%d answers, %d runs", len(got), send.Runs())
		}
	})
}

type telling struct {
	*testtools.Tool
	says func(jsontext.Value) string
}

func (t telling) Touches(args jsontext.Value) string { return t.says(args) }

func TestWhatACallTouches(t *testing.T) {
	var bench testtools.Bench
	for want, says := range map[string]func(jsontext.Value) string{
		`It sends {"n":1}.`: func(a jsontext.Value) string { return " It sends " + string(a) + ".\n" },
		"It calls the tool send, which can change something.":  func(jsontext.Value) string { return " " },
		"It calls the tool send, which can change something. ": func(jsontext.Value) string { panic("no") },
	} {
		got := touches(knownTool{telling{bench.New("send", log.EffectOnce, nil), says}, log.EffectOnce}, `{"n":1}`)
		if got != strings.TrimSpace(want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
