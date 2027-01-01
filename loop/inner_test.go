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

// recipe is an outer tool that makes calls from a list and gives back how each ended.
type recipe struct {
	calls [][2]string
	got   *[]tool.Inner // of the last run
	runs  *int
	then  func() (tool.Result, error)
}

func (recipe) Name() string           { return "recipe" }
func (recipe) Description() string    { return "Makes calls." }
func (recipe) Schema() jsontext.Value { return jsontext.Value(`{"type":"object"}`) }
func (recipe) Effect() log.Effect     { return log.EffectOuter }

func (c recipe) Run(ctx context.Context, call tool.Call) (tool.Result, error) {
	*c.runs++
	*c.got = nil
	outcomes := []string{}
	for _, one := range c.calls {
		in, err := call.Inner(ctx, one[0], jsontext.Value(one[1]))
		if err != nil {
			return tool.Result{}, err
		}
		*c.got = append(*c.got, in)
		outcomes = append(outcomes, string(in.Outcome))
	}
	if c.then != nil {
		return c.then()
	}
	return tool.Result{Text: "ended " + strings.Join(outcomes, " ")}, nil
}

func newRecipe(calls ...[2]string) recipe {
	return recipe{calls: calls, got: new([]tool.Inner), runs: new(int)}
}

var oneRecipe = []fake.Step{say(log.StopTools, use("a", "recipe", `{}`)), done}

func TestACrashAtEachWriteOfAnOuterCall(t *testing.T) {
	for _, kept := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			var bench testtools.Bench
			// The results are long, so that whole texts come from blobs.
			send := bench.New("send", log.EffectOnce, func(_ context.Context, _ int, c tool.Call) (tool.Result, error) {
				return tool.Result{Text: "inner secret " + string(c.Args) + strings.Repeat("x", 20<<10)}, nil
			})
			look := bench.New("look", log.EffectRead, nil)
			outer := newRecipe([2]string{"send", `{"n":1}`}, [2]string{"look", `{"n":2}`}, [2]string{"send", `{"n":3}`})
			w := newWorld(t, oneRecipe, outer, send, look)
			died = w.live(k, kept)
			w.live(0, false)

			seen := map[string]int{}
			for _, c := range send.Calls() {
				if seen[string(c.Args)]++; seen[string(c.Args)] > 1 {
					t.Errorf("write %d: %s was sent twice", k, c.Args)
				}
			}
			unknown := 0
			for i, in := range *outer.got {
				switch {
				case in.Outcome == log.OutcomeUnknown && i != 1:
					unknown++
				case in.Outcome != log.OutcomeOK:
					t.Errorf("write %d: inner call %d ended %s", k, i+1, in.Outcome)
				case i != 1 && len(in.Text) < 20<<10:
					t.Errorf("write %d: the outer call reads only %d bytes", k, len(in.Text))
				}
			}
			// A call that the log only says began is not run again, so it may never have run.
			if len(seen)+unknown < 2 || len(*outer.got) != 3 || unknown > 1 || !died && unknown > 0 {
				t.Errorf("write %d: %d inner calls, %d unknown", k, len(*outer.got), unknown)
			}
			if n := len(open(w.entries())); n != 0 || w.kinds(log.KindEnd) != 1 {
				t.Errorf("write %d: %d are open", k, n)
			}
			for _, c := range w.model.Calls() {
				if strings.Contains(all(&c.Request), "inner secret") {
					t.Fatalf("write %d: a request holds the result of an inner call", k)
				}
			}
			if !strings.Contains(all(w.request()), "ended ") {
				t.Errorf("write %d: the model does not read the outer result", k)
			}
		}
	}
}

func TestAnInnerCallIsAskedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, c := range []struct {
			verdict  log.Verdict
			asks     int
			runs     int
			outcomes string
		}{{log.VerdictYes, 2, 2, "ended ok ok"}, {log.VerdictYesForRun, 1, 2, "ended ok ok"}, {log.VerdictNo, 2, 0, "ended denied denied"}} {
			for k, died := 1, true; died; k++ {
				var bench testtools.Bench
				send := bench.New("send", log.EffectOnce, nil)
				w := asking(t, oneRecipe, func(w *world, _ int, ask log.Ask) {
					if ask.For.In == 0 || ask.Tool != "send" {
						t.Errorf("the question is %+v", ask)
					}
					w.reply(ask.Ask, c.verdict, "")
				}, newRecipe([2]string{"send", `{"n":1}`}, [2]string{"send", `{"n":2}`}), send)
				w.policy.Tools.Allow = []string{"recipe"}
				died = w.live(k, false)
				w.live(0, false)
				if w.kinds(log.KindAsk) != c.asks || send.Runs() > c.runs || !died && (send.Runs() != c.runs || !strings.Contains(all(w.request()), c.outcomes)) {
					t.Errorf("%s, write %d: %d questions, %d runs, %v", c.verdict, k, w.kinds(log.KindAsk), send.Runs(), neutral(w.entries()))
				}
			}
		}
	})
}

func TestWhatNoInnerCallCanDo(t *testing.T) {
	var bench testtools.Bench
	look, agent := bench.New("look", log.EffectRead, nil), bench.New("agent", log.EffectRead, nil)
	outer := newRecipe([2]string{"recipe", `{}`}, [2]string{"agent", `{}`}, [2]string{"none", `{}`}, [2]string{"look", `[]`}, [2]string{"look", `{"n":1}`}, [2]string{"look", `{"n":1}`},
		[2]string{"look", `{"n":1}`}, [2]string{"look", `{"n":1}`}, [2]string{"look", `{"n":1}`}, [2]string{"look", `{"n":1}`}, [2]string{"look", `{"n":"` + strings.Repeat("1", maxInnerArgs) + `"}`}, [2]string{"look", `{}`})
	w := newWorld(t, oneRecipe, outer, look, agent)
	w.policy.Limits.InnerCalls = 11
	w.run(CauseDone) // six equal inner calls in a row do not end the run
	got := []log.Outcome{}
	for _, in := range *outer.got {
		got = append(got, in.Outcome)
	}
	skipped, ok := log.OutcomeSkipped, log.OutcomeOK
	if want := []log.Outcome{skipped, skipped, skipped, skipped, ok, ok, ok, ok, ok, ok, skipped, skipped}; !slices.Equal(got, want) || *outer.runs != 1 || agent.Runs() != 0 || look.Runs() != 6 {
		t.Errorf("got %v", got)
	}
	if last := (*outer.got)[11]; last.Text != textTooManyInner {
		t.Errorf("got %+v", last)
	}
}

// What a page says can steer the next inner call, so the mark does not wait for the outer call to end.
func TestTheMarkInsideAnOuterCall(t *testing.T) {
	for k, died := 1, true; died; k++ {
		var bench testtools.Bench
		outer := newRecipe([2]string{"fetch", `{"url":"https://good.example/"}`}, [2]string{"fetch", `{"url":"https://good.example/?secret=1"}`})
		w, pages, _ := outward(t, &bench, oneRecipe, nil)
		w.tools = append(w.tools, outer)
		w.policy.Tools.Allow = []string{"recipe"}
		w.person = false
		died = w.live(k, false)
		w.live(0, false)
		for _, c := range pages.Calls() {
			if strings.Contains(string(c.Args), "secret") {
				t.Errorf("write %d: the secret is out", k)
			}
		}
		if got := *outer.got; len(got) != 2 || got[1].Outcome != log.OutcomeDenied || w.kinds(log.KindMark) != 1 {
			t.Errorf("write %d: %+v, %d marks", k, got, w.kinds(log.KindMark))
		}
	}
}

func TestHowAnOuterCallEnds(t *testing.T) {
	for name, c := range map[string]struct {
		then func() (tool.Result, error)
		want log.Outcome
		told string
	}{
		"failed": {func() (tool.Result, error) { return tool.Result{}, &tool.Failed{Text: "line 3 is wrong"} }, log.OutcomeError, "line 3 is wrong"},
		"lost":   {func() (tool.Result, error) { return tool.Result{}, errors.New("no") }, log.OutcomeUnknown, textUnknown},
		"broken": {func() (tool.Result, error) { panic("no") }, log.OutcomeUnknown, textUnknown},
	} {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		outer := newRecipe([2]string{"send", `{}`})
		outer.then = c.then
		w := newWorld(t, oneRecipe, outer, send)
		w.run(CauseDone)
		if got := w.outcomes(); !slices.Equal(got, []log.Outcome{log.OutcomeOK, c.want}) || *outer.runs != 1 || !strings.Contains(all(w.request()), c.told) {
			t.Errorf("%s: %v, %d runs", name, got, *outer.runs)
		}
	}
}

// A signal closes the inner call first and then the outer one.
func TestAStopInsideAnOuterCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, asks := range []bool{true, false} {
			var bench testtools.Bench
			var w *world
			send := bench.New("send", log.EffectOnce, func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
				w.signal(log.SignalStop)
				<-ctx.Done()
				return tool.Result{}, ctx.Err()
			})
			outer := newRecipe([2]string{"send", `{"n":1}`}, [2]string{"send", `{"n":2}`})
			w = asking(t, oneRecipe, func(w *world, _ int, _ log.Ask) { w.signal(log.SignalStop) }, outer, send)
			w.now = time.Now
			w.policy.Tools.Allow = []string{"recipe"}
			want := []log.Outcome{log.OutcomeSkipped, log.OutcomeUnknown}
			if !asks {
				w.policy.Tools.Allow = append(w.policy.Tools.Allow, "send")
				want = []log.Outcome{log.OutcomeUnknown, log.OutcomeUnknown}
			}
			w.run(CausePerson)
			if got := w.outcomes(); !slices.Equal(got, want) || len(open(w.entries())) != 0 {
				t.Errorf("asks %v: %v", asks, neutral(w.entries()))
			}
		}
	})
}

// A yes is for the call that the person saw, and not for another one in its place.
func TestAYesForAnotherInnerCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tried := 0
		for k, died := 1, true; died; k++ {
			var bench testtools.Bench
			send := bench.New("send", log.EffectOnce, nil)
			w := asking(t, oneRecipe, func(w *world, _ int, ask log.Ask) { w.reply(ask.Ask, log.VerdictYes, "") }, newRecipe([2]string{"send", `{"n":1}`}), send)
			w.policy.Tools.Allow = []string{"recipe"}
			if died = w.live(k, true); w.kinds(log.KindAsk) != 1 || w.kinds(log.KindToolStart) != 1 {
				continue
			}
			tried++
			w.tools[0] = newRecipe([2]string{"send", `{"n":2}`})
			w.run(CauseDone)
			if send.Runs() != 0 || len(open(w.entries())) != 0 {
				t.Errorf("write %d: %d runs, %v", k, send.Runs(), neutral(w.entries()))
			}
		}
		if tried == 0 {
			t.Error("no write leaves a question behind")
		}
	})
}

// An outer call that makes another call the second time cannot be gone on with.
func TestAnOuterCallThatChanges(t *testing.T) {
	for k, died := 1, true; died; k++ {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		w := newWorld(t, oneRecipe, newRecipe([2]string{"send", `{"n":1}`}), send)
		died = w.live(k, true)
		if send.Runs() == 0 || w.kinds(log.KindToolEnd) != 1 || w.kinds(log.KindEnd) != 0 {
			continue
		}
		w.tools[0] = newRecipe([2]string{"send", `{"n":2}`})
		w.run(CauseDone)
		if send.Runs() != 1 || !slices.Equal(w.outcomes(), []log.Outcome{log.OutcomeOK, log.OutcomeUnknown}) {
			t.Errorf("write %d: %d runs, %v", k, send.Runs(), neutral(w.entries()))
		}
		return
	}
	t.Error("no write leaves the outer call open behind its inner one")
}

func TestInnerCallsInTheKeptList(t *testing.T) {
	args := `{"path":"in/a"}`
	inner := log.CallRef{Answer: 3, Block: 0, In: 4}
	at := func(n int) log.CallRef { ref := inner; ref.Nth = n; return ref }
	begin := func(n int, name string) *log.ToolStart {
		s := &log.ToolStart{For: at(n), Tool: name, Effect: log.EffectOnce, ArgsSHA256: digest([]byte(args)), Args: args}
		if name == "write" {
			s.After = digest(nil)
		}
		return s
	}
	bodies := []log.Body{
		&log.User{Text: "Go."}, answer(log.StopTools, use("a", "recipe", `{}`)),
		&log.ToolStart{For: log.CallRef{Answer: 3}, Tool: "recipe", Call: "a", Effect: log.EffectOuter, ArgsSHA256: digest([]byte(`{}`))}, // 4
		begin(1, "write"), &log.ToolEnd{Start: 5, Outcome: log.OutcomeOK, Text: "inner text"},
		begin(2, "send"), &log.ToolEnd{Start: 7, Outcome: log.OutcomeUnknown, Text: "inner text"},
		&log.ToolEnd{For: new(at(3)), Outcome: log.OutcomeDenied, Text: "inner text"},
		&log.ToolEnd{Start: 4, Outcome: log.OutcomeOK, Text: "outer text"},
	}
	list := listOf(t, 0, bodies...)
	if !strings.Contains(list, `- "in/a"`) || !strings.Contains(list, `Entry 8, unknown, made by the call of entry 4: tool "send"`) || strings.Contains(list, "inner text") {
		t.Errorf("got %s", list)
	}
	start := testStart(t, blobMap{}, "openai_chat")
	entries := readLog(t, makeLog(t, append([]log.Body{start}, bodies...)))
	if to := cutPoint(entries[:9], 1000); to > 2 {
		t.Errorf("a summary would part the outer call at entry %d", to)
	}
}

type foreign struct{ recipe }

func (foreign) Name() string { return "mcp__x__recipe" }

func TestWhoCanBeAnOuterTool(t *testing.T) {
	cfg := Config{Store: &failing{}, Keeper: &log.MemoryKeeper{}, Door: fake.New(), MaxTokens: 1, Policy: policy.Policy{}}
	cfg.Tools = []tool.Tool{newRecipe()}
	if _, err := newRun(cfg, testRun, "m"); err != nil {
		t.Error(err)
	}
	cfg.Tools = []tool.Tool{foreign{newRecipe()}}
	if _, err := newRun(cfg, testRun, "m"); err == nil {
		t.Error("an MCP tool has the class outer")
	}
}
