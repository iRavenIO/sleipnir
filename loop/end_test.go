package loop

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop/crashtest"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

// Every cause has a result and a sentence, and the log takes the end.
func TestEnds(t *testing.T) {
	for cause, end := range ends {
		if end.Cause != "" || !strings.HasSuffix(end.Sentence, ".") ||
			!slices.Contains([]log.Result{log.ResultCompleted, log.ResultFailed, log.ResultStopped}, end.Result) {
			t.Errorf("%s: %+v", cause, end)
		}
	}
}

// count gives a new answer for ever, each with one call.
func countingModel(stop log.Stop, blocks func(n int) []log.Block) *fake.Model {
	n := 0
	return fake.NewFunc(func(*door.Request) fake.Step {
		n++
		return say(stop, blocks(n)...)
	})
}

func (w *world) create(limits log.Limits) *Run {
	w.t.Helper()
	r, err := Start(w.t.Context(), w.config(w.disk.Open(0, false)), Create{
		Run: w.id, Model: "small", Door: "anthropic_messages", Task: "Go.", Person: true, Limits: limits,
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func goes(t *testing.T, r *Run, cause string) {
	t.Helper()
	if end, err := r.Go(t.Context()); err != nil || end == nil || end.Cause != cause || end.Result != ends[cause].Result || end.Sentence != ends[cause].Sentence {
		t.Fatalf("got %+v, %v, want %s", end, err, cause)
	}
	if req, err := Messages(t.Context(), r.Entries(), r.cfg.Store); err != nil || req.Open != 0 {
		t.Errorf("after the end: %+v, %v", req, err)
	}
}

func (w *world) kinds(kind log.Kind) int {
	n := 0
	for _, e := range w.entries() {
		if e.Body.Kind() == kind {
			n++
		}
	}
	return n
}

func TestTheLimitOfTurns(t *testing.T) {
	var bench testtools.Bench
	look := bench.New("look", log.EffectRead, nil)
	w := newWorld(t, nil, look)
	w.model = countingModel(log.StopTools, func(n int) []log.Block { return []log.Block{use("a", "look", fmt.Sprintf(`{"n":%d}`, n))} })
	r := w.create(log.Limits{Turns: 3})
	goes(t, r, CauseTurns)
	if look.Runs() != 3 {
		t.Errorf("%d turns", look.Runs())
	}
	// Each message has its own turns.
	w.send("More.")
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	goes(t, r, CauseTurns)
	if look.Runs() != 6 {
		t.Errorf("%d turns after the second message", look.Runs())
	}
}

// Whatever write kills the program, no model call goes beyond the limit, also after a second message.
func TestTheLimitOfModelCalls(t *testing.T) {
	for _, kept := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			var bench testtools.Bench
			w := newWorld(t, nil, bench.New("look", log.EffectRead, nil))
			w.model = countingModel(log.StopTools, func(n int) []log.Block { return []log.Block{use("a", "look", fmt.Sprintf(`{"n":%d}`, n))} })
			limits := log.Limits{ModelCalls: 3}
			store := w.disk.Open(k, kept)
			create := Create{Run: w.id, Model: "small", Door: "openai_chat", Task: "Go.", Person: true, Limits: limits}
			r, err := Start(t.Context(), w.config(store), create)
			if err == nil {
				_, err = r.Go(t.Context())
			}
			died = store.Dead()
			if died != errors.Is(err, crashtest.ErrDead) {
				t.Fatalf("write %d: %v", k, err)
			}
			again := func() *Run {
				r, err := Resume(t.Context(), w.config(w.disk.Open(0, false)), ResumeOptions{})
				if errors.Is(err, ErrNoRun) {
					r, err = Start(t.Context(), w.config(w.disk.Open(0, false)), create)
				}
				return must[*Run](t)(r, err)
			}
			goes(t, again(), CauseModelCalls)
			w.send("More.")
			goes(t, again(), CauseModelCalls)
			if n := w.kinds(log.KindModelStart); n != 3 || len(w.model.Calls()) > 3 {
				t.Errorf("write %d: %d calls in the log, %d sent", k, n, len(w.model.Calls()))
			}
		}
	}
}

func TestLimitsThatNobodyMayHave(t *testing.T) {
	if l, err := fillLimits(log.Limits{}); err != nil || l != (log.Limits{Turns: 50, Minutes: 30, ModelCalls: 300}) {
		t.Errorf("got %+v, %v", l, err)
	}
	for _, l := range []log.Limits{{Turns: 51}, {Minutes: 31}, {ModelCalls: 301}, {Turns: -1}, {Minutes: -1}, {ModelCalls: -1}} {
		if _, err := fillLimits(l); err == nil {
			t.Errorf("%+v was taken", l)
		}
	}
}

func TestTheSameCallAgainAndAgain(t *testing.T) {
	for name, model := range map[string]*fake.Model{
		"one in each answer": countingModel(log.StopTools, func(int) []log.Block { return []log.Block{use("a", "act", "{}")} }),
		"all in one answer": countingModel(log.StopTools, func(int) []log.Block {
			return []log.Block{use("a", "act", "{}"), use("b", "act", "{}"), use("c", "act", "{}"), use("d", "act", "{}"), use("e", "act", "{}"), use("f", "act", "{}")}
		}),
	} {
		t.Run(name, func(t *testing.T) {
			var bench testtools.Bench
			act := bench.New("act", log.EffectOnce, nil)
			w := newWorld(t, nil, act)
			w.model = model
			r := w.create(log.Limits{})
			goes(t, r, CauseLoop)
			if act.Runs() != 5 {
				t.Errorf("%d runs", act.Runs())
			}
			if words := neutral(w.entries()); name == "all in one answer" && words[len(words)-2] != fmt.Sprintf("tool_end of call 6, skipped %q", textEnded) {
				t.Errorf("the sixth ended as %s", words[len(words)-2])
			}
			w.send("Once more.")
			goes(t, r, CauseLoop)
			if act.Runs() != 10 {
				t.Errorf("%d runs after a message", act.Runs())
			}
		})
	}
	var bench testtools.Bench
	act, other := bench.New("act", log.EffectOnce, nil), bench.New("other", log.EffectOnce, nil)
	w := newWorld(t, nil, act, other)
	w.model = countingModel(log.StopTools, func(n int) []log.Block {
		name := "act"
		if n%5 == 0 {
			name = "other"
		}
		return []log.Block{use("a", name, "{}")}
	})
	goes(t, w.create(log.Limits{Turns: 12}), CauseTurns)
}

func TestAnAnswerThatIsCutOff(t *testing.T) {
	for _, stop := range []log.Stop{log.StopLength, log.StopInvalid} {
		var bench testtools.Bench
		act := bench.New("act", log.EffectRepeat, nil)
		w := newWorld(t, nil, act)
		w.model = countingModel(stop, func(n int) []log.Block {
			if n%2 == 0 {
				return []log.Block{text("Half"), use("a", "act", `{"path":"cu`)}
			}
			return []log.Block{text("Half")}
		})
		r := w.create(log.Limits{})
		goes(t, r, CauseCutOff)
		if calls := w.model.Calls(); len(calls) != 4 || act.Runs() != 0 {
			t.Errorf("%s: %d model calls, %d runs", stop, len(calls), act.Runs())
		} else if m := calls[1].Request.Messages; m[len(m)-1].Blocks[0].Text != cutOff {
			t.Errorf("%s: it was asked to go on with %+v", stop, m[len(m)-1])
		}
		// A good answer in between starts the count anew.
		w.model = countingModel(stop, nil)
		n := 0
		w.model = fake.NewFunc(func(*door.Request) fake.Step {
			n++
			switch {
			case n == 8:
				return done
			case n == 4:
				return say(log.StopTools, use("a", "act", "{}"))
			}
			return say(stop, text("Half"))
		})
		w.send("More.")
		goes(t, must[*Run](t)(w.takeUp(w.disk.Open(0, false))), CauseDone)
	}
}

// A paused answer is sent back as it is.
func TestAPausedAnswer(t *testing.T) {
	w := newWorld(t, []fake.Step{say(log.StopPaused, text("Wait.")), done})
	goes(t, w.create(log.Limits{}), CauseDone)
	if m := w.model.Calls()[1].Request.Messages; len(m) != 2 || m[1].Role != door.RoleAssistant {
		t.Errorf("got %+v", m)
	}
}

// The second of two calls was cut in the middle. Neither runs, and each door gets a request that it can take.
func TestCutCallsOnThreeDoors(t *testing.T) {
	for name, make := range map[string]func(b, k string) door.Door{
		"anthropic_messages": func(b, k string) door.Door { return door.NewMessages(b, k) },
		"openai_responses":   func(b, k string) door.Door { return door.NewResponses(b, k) },
		"openai_chat":        func(b, k string) door.Door { return door.NewChat(b, k) },
	} {
		t.Run(name, func(t *testing.T) {
			var bench testtools.Bench
			act := bench.New("act", log.EffectRead, nil)
			w := newWorld(t, []fake.Step{say(log.StopLength, use("one", "act", `{"n":1}`), use("two", "act", `{"path":"cu`)), done}, act)
			goes(t, w.create(log.Limits{}), CauseDone)
			if act.Runs() != 0 {
				t.Errorf("%d runs", act.Runs())
			}
			var body string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				body = string(data)
				w.WriteHeader(http.StatusTeapot)
			}))
			defer server.Close()
			_, _ = make(server.URL, "test-key").Call(t.Context(), &w.model.Calls()[1].Request, door.Options{Model: "m", MaxTokens: 1}, nil)
			empty := `"{}"`
			if name == "anthropic_messages" {
				empty = `"input":{}`
			}
			if strings.Count(body, textCutOff) != 2 || strings.Count(body, empty) != 1 || strings.Contains(body, `cu"`) || !strings.Contains(body, "two") {
				t.Errorf("sent %s", body)
			}
		})
	}
}

// waits runs until its time is over or its context ends.
func waits(d time.Duration) testtools.Func {
	return func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
		select {
		case <-time.After(d):
			return tool.Result{Text: "over"}, nil
		case <-ctx.Done():
			return tool.Result{}, ctx.Err()
		}
	}
}

func TestTheRunningTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		read, act := bench.New("read", log.EffectRead, waits(3*time.Minute)), bench.New("act", log.EffectOnce, waits(time.Hour))
		w := newWorld(t, []fake.Step{
			say(log.StopTools, use("a", "read", "{}")), done, say(log.StopTools, use("a", "read", "{}"), use("b", "act", "{}"), use("c", "act", "{}")),
		}, read, act)
		w.now = time.Now
		r := w.create(log.Limits{Minutes: 10})
		goes(t, r, CauseDone)
		time.Sleep(5 * time.Hour) // the run has ended, so this is no running time
		w.send("More.")
		began := time.Now()
		goes(t, r, CauseMinutes)
		if d := time.Since(began); d < 7*time.Minute || d > 7*time.Minute+lookEvery {
			t.Errorf("it ran for %v more", d)
		}
		words := neutral(w.entries())
		sameWords(t, words[len(words)-3:], []string{
			fmt.Sprintf("tool_end of entry 15, unknown %q", textUnknown), fmt.Sprintf("tool_end of call 4, skipped %q", textStopped), "end stopped minutes",
		})
		// The time is used up, and a message does not bring any back.
		w.send("More.")
		goes(t, must[*Run](t)(w.takeUp(w.disk.Open(0, false))), CauseMinutes)
	})
}

func TestUsedTime(t *testing.T) {
	id, of := log.NewAskID(), log.CallRef{Answer: 4}
	at := func(minute int, b log.Body) log.Entry {
		return log.Entry{At: testNow.Add(time.Duration(minute) * time.Minute), Body: b}
	}
	for name, c := range map[string]struct {
		entries   []log.Entry
		now, want int
	}{
		"work, a question, a crash and an end": {[]log.Entry{
			at(0, &log.Start{}), at(1, &log.User{}), at(3, &log.Ask{Ask: id}),
			at(100, &log.Answer{Ask: id}), at(101, &log.ModelStart{}), // 4
			at(200, &log.Resume{}), at(202, &log.Assistant{}), at(203, &log.End{}), // 7
			at(5000, &log.User{}),
		}, 5001, 8},
		"a sleep before the end of a call": {[]log.Entry{
			at(0, &log.Start{}), at(2, &log.ToolStart{}), at(802, &log.ToolEnd{}), at(802, &log.Resume{Slept: 798 * 60}),
		}, 803, 5},
		"a clock that was put back": {[]log.Entry{at(0, &log.Start{}), at(-60, &log.User{}), at(-58, &log.ModelStart{})}, -57, 3},
		"a question whose call was closed": {[]log.Entry{
			at(0, &log.Start{}), at(1, &log.Ask{Ask: id, For: of}), at(50, &log.Resume{}), at(51, &log.ToolEnd{For: &of}),
		}, 100, 50},
		"more sleep than work": {[]log.Entry{
			at(0, &log.Start{}), at(10, &log.Resume{}), at(15, &log.Resume{Slept: 90 * 60}),
		}, 25, 10},
	} {
		if got := used(c.entries, testNow.Add(time.Duration(c.now)*time.Minute)); got != time.Duration(c.want)*time.Minute {
			t.Errorf("%s: %v, want %d minutes", name, got, c.want)
		}
	}
}

// Whatever the clock does, what it takes for a sleep and what counts as running time fit together: only the work is
// left. A step is a change of the clock, with an entry after it or not.
func TestTheClock(t *testing.T) {
	type step struct {
		by    time.Duration
		entry bool
	}
	id := log.NewAskID()
	for name, c := range map[string]struct {
		last  log.Body
		steps []step
		slept int64
		used  time.Duration
	}{
		"it goes on":                  {&log.User{}, []step{{time.Minute, false}, {time.Minute, true}}, 0, 2 * time.Minute},
		"it jumps":                    {&log.User{}, []step{{time.Hour, false}, {time.Second, true}}, 3600, time.Second},
		"back":                        {&log.User{}, []step{{-time.Hour, true}, {time.Second, true}}, 0, time.Second},
		"back and forward":            {&log.User{}, []step{{-time.Hour, false}, {time.Hour, false}, {time.Second, true}}, 0, time.Second},
		"back, an entry, forward":     {&log.User{}, []step{{-time.Hour, true}, {time.Hour, false}, {time.Second, true}}, 3600, time.Second},
		"back, an entry and a sleep":  {&log.User{}, []step{{-time.Hour, true}, {50 * time.Minute, false}, {time.Second, true}}, 3000, time.Second},
		"back, and a sleep beyond it": {&log.User{}, []step{{-time.Hour, false}, {3 * time.Hour, false}, {time.Second, true}}, 7200, time.Second},
		"a question is open":          {&log.Ask{Ask: id}, []step{{5 * time.Hour, true}}, 0, 0},
		"the run has ended":           {&log.End{}, []step{{5 * time.Hour, false}}, 0, 0},
	} {
		now := testNow
		r := &Run{cfg: Config{Now: func() time.Time { return now }}, read: now, entries: []log.Entry{{Seq: 1, At: now, Body: c.last}}}
		for _, s := range c.steps {
			now = now.Add(s.by)
			r.clock()
			if s.entry {
				r.entries = append(r.entries, log.Entry{Seq: uint64(len(r.entries) + 1), At: now, Body: &log.Mark{}})
			}
		}
		slept := r.slept
		entries := append(r.Entries(), log.Entry{At: now, Body: &log.Resume{Slept: max(slept, 1)}})
		if slept == 0 {
			entries = r.Entries()
		}
		if got := used(entries, now); slept != c.slept || got != c.used {
			t.Errorf("%s: %d seconds of sleep, %v of running time", name, slept, got)
		}
	}
}

// The clock is put back an hour while a tool runs, and later it comes forward again or the process sleeps.
func TestAClockThatIsPutBack(t *testing.T) {
	for _, jump := range []time.Duration{50 * time.Minute, time.Hour} {
		now := testNow
		var bench testtools.Bench
		act := bench.New("act", log.EffectOnce, func(_ context.Context, n int, _ tool.Call) (tool.Result, error) {
			now = now.Add([]time.Duration{-time.Hour, jump}[n-1])
			return tool.Result{}, nil
		})
		w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "act", "{}"), use("b", "act", "{}")), done}, act)
		w.now = func() time.Time { return now }
		goes(t, w.create(log.Limits{}), CauseDone)
		if d := used(w.entries(), now); d != 0 {
			t.Errorf("%v: %v of running time", jump, d)
		}
	}
}

// The process sleeps in the last call of the model, and the run ends at once. The next message has its time.
func TestASleepRightBeforeTheEnd(t *testing.T) {
	now := testNow
	w := newWorld(t, nil)
	w.model = fake.NewFunc(func(*door.Request) fake.Step {
		now = now.Add(5 * time.Hour)
		return done
	})
	w.now = func() time.Time { return now }
	r := w.create(log.Limits{})
	if err := r.takeItems(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.ask(t.Context(), must[*door.Request](t)(r.request(t.Context()))); err != nil {
		t.Fatal(err)
	}
	if err := r.end(t.Context(), CauseDone, textEnded); err != nil {
		t.Fatal(err)
	}
	if d := used(w.entries(), now); d != 0 || w.kinds(log.KindResume) != 1 {
		t.Errorf("%v of running time, %v", d, neutral(w.entries()))
	}
}

// The caller's context ends while the process sleeps. The next holder does not take the sleep for running time.
func TestASleepThatEndsTheContext(t *testing.T) {
	now := testNow
	ctx, stop := context.WithCancel(t.Context())
	var bench testtools.Bench
	act := bench.New("act", log.EffectOnce, func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
		now = now.Add(5 * time.Hour)
		stop()
		return tool.Result{}, ctx.Err()
	})
	w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "act", "{}"), use("b", "act", "{}")), done}, act)
	w.now = func() time.Time { return now }
	if end, err := w.create(log.Limits{}).Go(ctx); end != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, %v", end, err)
	}
	if n := len(open(w.entries())); n != 0 || act.Runs() != 1 {
		t.Errorf("%d are open, %d runs", n, act.Runs())
	}
	goes(t, must[*Run](t)(w.takeUp(w.disk.Open(0, false))), CauseDone)
}

// The caller's context ends in the moment in which the run is over. Go gives the end or the error of the context, and
// never an error that only the loop knows.
func TestTheContextEndsWithTheRun(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	w := newWorld(t, nil)
	w.model = fake.NewFunc(func(*door.Request) fake.Step {
		stop()
		return done
	})
	end, err := w.create(log.Limits{}).Go(ctx)
	if last := w.entries()[len(w.entries())-1].Body.Kind(); err == nil && (end == nil || end.Cause != CauseDone || last != log.KindEnd) {
		t.Errorf("got %v and no error, the last entry is %s", end, last)
	} else if err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	goes(t, must[*Run](t)(w.takeUp(w.disk.Open(0, false))), CauseDone)
}

// The process sleeps with a call in flight, and the call comes back before anybody looks at the clock. The sleep is not
// taken for running time.
func TestASleepThatACallNoticesFirst(t *testing.T) {
	now := testNow
	var bench testtools.Bench
	act := bench.New("act", log.EffectOnce, func(context.Context, int, tool.Call) (tool.Result, error) {
		now = now.Add(5 * time.Hour)
		return tool.Result{}, nil
	})
	w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "act", "{}")), done}, act)
	w.now = func() time.Time { return now }
	r := w.create(log.Limits{})
	goes(t, r, CauseDone)
	resume, ok := w.entries()[6].Body.(*log.Resume)
	if !ok || resume.Slept != 5*60*60 {
		t.Errorf("got %v", neutral(w.entries()))
	}
	if d := used(w.entries(), now); d != 0 {
		t.Errorf("%v of running time", d)
	}
}

func (w *world) signal(s log.SignalType) {
	w.t.Helper()
	item, err := log.MarshalItem(&log.Signal{Signal: s})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.disk.Open(0, false).PutItem(w.t.Context(), log.NewItemID(), item); err != nil {
		w.t.Fatal(err)
	}
}

// A person stops the run while a tool runs: the call is cut, the rest does not begin, and the run ends.
func TestAPersonStopsTheRun(t *testing.T) {
	for _, signal := range []log.SignalType{log.SignalStop, log.SignalInterrupt} {
		for _, look := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, look %v", signal, look), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var bench testtools.Bench
					act := bench.New("act", log.EffectOnce, waits(20*time.Minute))
					w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "act", "{}"), use("b", "act", "{}")), done}, act)
					w.now = time.Now
					r := w.create(log.Limits{})
					began := time.Now()
					go func() {
						time.Sleep(time.Second)
						w.signal(signal)
						if look {
							r.Look()
						}
					}()
					goes(t, r, CausePerson)
					if d := time.Since(began); act.Runs() != 1 || d > lookEvery || (look && d != time.Second) {
						t.Errorf("%d runs, after %v", act.Runs(), d)
					}
					words := neutral(w.entries())
					sameWords(t, words[5:], []string{
						fmt.Sprintf("tool_end of entry 5, unknown %q", textUnknown), fmt.Sprintf("tool_end of call 2, skipped %q", textStopped), "signal", "end stopped person",
					})
					w.send("Go on.")
					goes(t, r, CauseDone)
				})
			})
		}
	}
}

// A message that comes with an interrupt goes on at once. One that comes with a stop opens the run after its end.
func TestAMessageAfterASignal(t *testing.T) {
	for signal, ends := range map[log.SignalType]int{log.SignalInterrupt: 1, log.SignalStop: 2} {
		w := newWorld(t, []fake.Step{done})
		w.signal(signal)
		w.send("Do this instead.")
		goes(t, w.create(log.Limits{}), CauseDone)
		if n := w.kinds(log.KindEnd); n != ends {
			t.Errorf("%s: %v", signal, neutral(w.entries()))
		}
	}
	// There is nothing to stop in a run that has ended.
	w := newWorld(t, []fake.Step{done})
	r := w.create(log.Limits{})
	goes(t, r, CauseDone)
	n := len(w.entries())
	w.signal(log.SignalStop)
	goes(t, r, CauseDone)
	if items, _ := r.cfg.Store.Items(t.Context()); len(w.entries()) != n || len(items) != 0 {
		t.Errorf("%d items wait, %v", len(items), neutral(w.entries()))
	}
}

// The program died between the stop and the end of the run. The stop is obeyed before a later message is read.
func TestAStopThatWasTakenBeforeACrash(t *testing.T) {
	w := newWorld(t, []fake.Step{done})
	r := w.create(log.Limits{})
	if _, err := r.append(t.Context(), &log.Signal{Item: log.NewItemID(), Signal: log.SignalStop}); err != nil {
		t.Fatal(err)
	}
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	goes(t, r, CauseDone)
	sameWords(t, neutral(w.entries()), []string{
		"start", "signal", "resume", "end stopped person", `user "Go."`, "model_start", `assistant done text "Done."`, "end completed done",
	})
}

// Whatever write kills the program while it stops, no call begins after the stop.
func TestACrashWhileTheRunStops(t *testing.T) {
	for _, kept := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			var bench testtools.Bench
			act := bench.New("act", log.EffectOnce, nil)
			w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "act", "{}")), done}, act)
			r := must[*Run](t)(w.start(w.disk.Open(0, false)))
			r.cfg.Store = &failsOnce{Store: r.cfg.Store, at: 5}
			if _, err := r.Go(t.Context()); !errors.Is(err, log.ErrBroken) {
				t.Fatal(err)
			}
			w.signal(log.SignalStop)
			died = w.live(k, kept)
			w.live(0, false)
			words := neutral(w.entries())
			if act.Runs() != 0 || w.kinds(log.KindSignal) != 1 || w.kinds(log.KindEnd) != 1 || words[len(words)-1] != "end stopped person" {
				t.Errorf("write %d: %d runs, %v", k, act.Runs(), words)
			}
		}
	}
}

// The gateway says that money is at its end, or does not hold the run to its ceiling. Nothing runs after that.
func TestTheEndOfTheMoney(t *testing.T) {
	reached := func(kind string) error {
		return &door.Error{Status: http.StatusTooManyRequests, Code: "ceiling_reached", Details: jsontext.Value(`{"subject_kind":"` + kind + `","window":"run"}`)}
	}
	for name, c := range map[string]struct {
		err   error
		cause string
	}{
		"the run's own ceiling": {reached("run"), CauseCeiling},
		"that of a team":        {reached("team"), CauseCeilingShared},
		"no details":            {&door.Error{Status: http.StatusTooManyRequests, Code: "ceiling_reached"}, CauseCeilingShared},
		"no ceiling in force":   {door.ErrNoCeiling, CauseNoCeiling},
	} {
		t.Run(name, func(t *testing.T) { start(t, []fake.Step{{Err: c.err}}).turn(t, c.cause) })
	}
	busy := &door.Error{Status: http.StatusTooManyRequests, Code: "rate_limited", Details: jsontext.Value(`{"subject_kind":"run"}`)}
	if _, err := start(t, []fake.Step{{Err: busy}}).Go(t.Context()); !errors.Is(err, busy) {
		t.Errorf("a gateway that is busy says nothing about the money: %v", err)
	}
}
