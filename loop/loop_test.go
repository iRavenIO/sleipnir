package loop

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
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

// say is a step of the scripted model.
func say(stop log.Stop, blocks ...log.Block) fake.Step {
	return fake.Step{Answer: &door.Answer{Raw: []byte("raw"), Blocks: blocks, Stop: stop}}
}

func use(id, name, args string) log.Block {
	return log.Block{Type: log.BlockToolCall, Call: id, Tool: name, Args: args}
}

var done = say(log.StopDone, text("Done."))

type fixture struct {
	*Run
	store  *log.FileStore
	keeper *log.MemoryKeeper
	model  *fake.Model
}

func start(t *testing.T, steps []fake.Step, tools ...tool.Tool) *fixture {
	t.Helper()
	f := &fixture{keeper: &log.MemoryKeeper{}, model: fake.New(steps...)}
	id := log.NewRunID()
	var err error
	if f.store, err = log.CreateFile(t.Context(), t.TempDir(), id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	f.Run, err = Start(t.Context(), Config{
		Store: f.store, Keeper: f.keeper, Door: f.model, Tools: tools, Policy: allowing(tools...), Program: "0.0.0", MaxTokens: 100,
		Now: func() time.Time { return at },
	}, Create{
		Run: id, Model: "small", Door: "anthropic_messages", System: []string{"Be short."}, Task: "Go.",
		Limits: log.Limits{Turns: 50, Minutes: 30, ModelCalls: 300},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// turn takes a turn that must end well, and checks that the file holds what the run remembers.
// turn lets the run go on to its end, and gives what stands in the log before that end.
func (f *fixture) turn(t *testing.T, cause string) []string {
	t.Helper()
	end, err := f.Go(t.Context())
	if err != nil || end == nil || end.Cause != cause {
		t.Fatalf("the run ended with %+v and %v, want %s", end, err, cause)
	}
	words := f.words(t)
	return words[:len(words)-1]
}

func (f *fixture) words(t *testing.T) []string {
	t.Helper()
	kept, err := f.store.Read(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(kept, f.Entries()) {
		t.Errorf("the file and the run differ")
	}
	return neutral(kept)
}

func sameWords(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRunWithFiveCalls(t *testing.T) {
	var bench testtools.Bench
	look, send, put := bench.New("look", log.EffectRead, nil), bench.New("send", log.EffectOnce, nil), bench.New("put", log.EffectRepeat, nil)
	f := start(t, []fake.Step{
		say(log.StopTools, text("I look."), use("a", "look", `{"n":1}`)),
		say(log.StopTools, use("b", "send", `{"n":2}`), use("c", "put", `{"n":3}`)),
		say(log.StopTools, use("a", "look", `{"n":4}`), use("e", "send", `{"n":5}`)),
		done,
	}, look, send, put)
	sameWords(t, f.turn(t, CauseDone), []string{
		`start`,
		`user "Go."`,
		`model_start`,
		`assistant tools text "I look." call look {"n":1}`,
		`tool_start of call 1, look read`,
		`tool_end of entry 5, ok "{\"n\":1}"`,
		`model_start`,
		`assistant tools call send {"n":2} call put {"n":3}`,
		`tool_start of call 2, send once`,
		`tool_end of entry 9, ok "{\"n\":2}"`,
		`tool_start of call 3, put repeat`,
		`tool_end of entry 11, ok "{\"n\":3}"`,
		`model_start`,
		`assistant tools call look {"n":4} call send {"n":5}`,
		`tool_start of call 4, look read`,
		`tool_end of entry 15, ok "{\"n\":4}"`,
		`tool_start of call 5, send once`,
		`tool_end of entry 17, ok "{\"n\":5}"`,
		`model_start`,
		`assistant done text "Done."`,
	})
	// The provider gave the id "a" twice. The names are the numbers of the entries, so they differ.
	calls := look.Calls()
	if calls[0].Name != f.id+"/5" || calls[1].Name != f.id+"/15" {
		t.Errorf("the names are %s and %s", calls[0].Name, calls[1].Name)
	}
	if last, known, _ := f.keeper.Last(t.Context(), f.id); !known || last != 17 {
		t.Errorf("the keeper has %d", last)
	}
	for i, c := range f.model.Calls() {
		if c.Request.Open != 0 || c.Options.Model != "small" || c.Options.MaxTokens != 100 {
			t.Errorf("request %d: %+v", i, c.Options)
		}
	}
	raw, err := f.store.GetBlob(t.Context(), f.Entries()[3].Body.(*log.Assistant).Raw, 0, -1)
	if err != nil || string(raw) != "raw" {
		t.Errorf("the bytes of the answer: %q, %v", raw, err)
	}
	if items, _ := f.store.Items(t.Context()); len(items) != 0 {
		t.Errorf("%d items wait", len(items))
	}
}

func TestReadsOverlapAndOthersRunAlone(t *testing.T) {
	var bench testtools.Bench
	both := make(chan struct{})
	look := bench.New("look", log.EffectRead, func(ctx context.Context, n int, _ tool.Call) (tool.Result, error) {
		if n == 2 {
			close(both)
		}
		select { // the first two come back only when both are here
		case <-both:
			return tool.Result{Text: "seen"}, nil
		case <-ctx.Done():
			return tool.Result{}, ctx.Err()
		}
	})
	send := bench.New("send", log.EffectOnce, nil)
	f := start(t, []fake.Step{say(log.StopTools,
		use("a", "look", "{}"), use("b", "look", "{}"), use("c", "send", "{}"), use("d", "send", "{}"), use("e", "look", "{}")), done}, look, send)
	f.turn(t, CauseDone)
	if bench.Most() != 2 || bench.Clashes() != 0 || look.Runs() != 3 || send.Runs() != 2 {
		t.Errorf("most %d, clashes %d, runs %d and %d", bench.Most(), bench.Clashes(), look.Runs(), send.Runs())
	}
}

func TestAtMostEightSideBySide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		release := make(chan struct{})
		look := bench.New("look", log.EffectRead, func(context.Context, int, tool.Call) (tool.Result, error) {
			<-release
			return tool.Result{}, nil
		})
		var calls []log.Block
		for i := range 30 {
			calls = append(calls, use(fmt.Sprint(i), "look", fmt.Sprintf(`{"n":%d}`, i)))
		}
		f := start(t, []fake.Step{say(log.StopTools, calls...), done}, look)
		over := make(chan struct{})
		go func() {
			defer close(over)
			f.turn(t, CauseDone)
		}()
		synctest.Wait() // until nothing moves any more: whoever may run is running
		if n := look.Runs(); n != maxSideBySide {
			t.Errorf("%d calls run", n)
		}
		close(release)
		<-over
		if bench.Most() != maxSideBySide || look.Runs() != 30 {
			t.Errorf("%d at once, %d runs", bench.Most(), look.Runs())
		}
	})
}

func TestHowACallEnds(t *testing.T) {
	cut := errors.New("the line was cut")
	lost := func(context.Context, int, tool.Call) (tool.Result, error) {
		return tool.Result{}, &tool.Unknown{Err: cut}
	}
	plain := func(context.Context, int, tool.Call) (tool.Result, error) { return tool.Result{}, cut }
	failed := func(context.Context, int, tool.Call) (tool.Result, error) {
		return tool.Result{}, fmt.Errorf("wrapped: %w", &tool.Failed{Text: "no route"})
	}
	onceLost := func(_ context.Context, n int, _ tool.Call) (tool.Result, error) {
		if n == 1 {
			return tool.Result{}, &tool.Unknown{Err: cut}
		}
		return tool.Result{Text: "at last"}, nil
	}
	both := func(context.Context, int, tool.Call) (tool.Result, error) {
		return tool.Result{}, &tool.Unknown{Err: &tool.Failed{Text: "step two: no route"}}
	}
	nothing := func(context.Context, int, tool.Call) (tool.Result, error) {
		var failed *tool.Failed
		return tool.Result{}, failed
	}
	writes := func(_ context.Context, _ int, call tool.Call) (tool.Result, error) {
		if string(call.Args) != `{ "a" : 1 }` {
			return tool.Result{}, &tool.Failed{Text: "other arguments: " + string(call.Args)}
		}
		return tool.Result{}, call.Args.Compact()
	}
	breaks := func(context.Context, int, tool.Call) (tool.Result, error) { panic("bang") }
	unknown := fmt.Sprintf("unknown %q", textUnknown)
	for _, c := range []struct {
		name   string
		effect log.Effect
		do     testtools.Func
		runs   int
		want   string
	}{
		{"once, lost", log.EffectOnce, lost, 1, unknown},
		{"once, an error of no kind", log.EffectOnce, plain, 1, unknown},
		{"once, broken", log.EffectOnce, breaks, 1, unknown},
		{"once, failed", log.EffectOnce, failed, 1, `error "no route"`},
		{"once, unknown and failed", log.EffectOnce, both, 1, unknown},
		{"once, an error that is nil", log.EffectOnce, nothing, 1, unknown},
		{"read, writes into its arguments", log.EffectRead, func(ctx context.Context, n int, call tool.Call) (tool.Result, error) {
			if result, err := writes(ctx, n, call); err != nil || n == 2 {
				return result, err
			}
			return tool.Result{}, cut
		}, 2, `ok ""`},
		{"repeat, lost twice", log.EffectRepeat, lost, 2, unknown},
		{"repeat, lost once", log.EffectRepeat, onceLost, 2, `ok "at last"`},
		{"repeat, failed", log.EffectRepeat, failed, 1, `error "no route"`},
		{"read, lost twice", log.EffectRead, lost, 2, fmt.Sprintf("error %q", textLostRead)},
		{"read, lost once", log.EffectRead, onceLost, 2, `ok "at last"`},
		{"read, broken", log.EffectRead, breaks, 2, fmt.Sprintf("error %q", textLostRead)},
	} {
		t.Run(c.name, func(t *testing.T) {
			var bench testtools.Bench
			act := bench.New("act", c.effect, c.do)
			f := start(t, []fake.Step{say(log.StopTools, use("a", "act", `{ "a" : 1 }`)), done}, act)
			var mu sync.Mutex
			var reports []string
			f.cfg.Report = func(s string) { mu.Lock(); defer mu.Unlock(); reports = append(reports, s) }
			words := f.turn(t, CauseDone)
			if got := words[5]; got != "tool_end of entry 5, "+c.want {
				t.Errorf("got %s", got)
			}
			if act.Runs() != c.runs {
				t.Errorf("it ran %d times, want %d", act.Runs(), c.runs)
			}
			lost := c.runs
			if strings.HasPrefix(c.want, "ok") || strings.Contains(c.want, "no route") {
				lost--
			}
			if len(reports) != lost {
				t.Errorf("%d reports, want %d: %q", len(reports), lost, reports)
			}
			for _, call := range act.Calls() {
				if call.Name != f.id+"/5" {
					t.Errorf("a try has the name %s", call.Name)
				}
			}
		})
	}
}

// What the person stops is closed in the log, and nothing is tried again.
func TestStoppedCalls(t *testing.T) {
	for effect, want := range map[log.Effect]string{
		log.EffectRead:   fmt.Sprintf("interrupted %q", textCutShort),
		log.EffectRepeat: fmt.Sprintf("unknown %q", textUnknown),
		log.EffectOnce:   fmt.Sprintf("unknown %q", textUnknown),
	} {
		t.Run(string(effect), func(t *testing.T) {
			var bench testtools.Bench
			ctx, stop := context.WithCancel(t.Context())
			act := bench.New("act", effect, func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
				stop()
				<-ctx.Done()
				return tool.Result{}, ctx.Err()
			})
			after := bench.New("after", log.EffectOnce, nil)
			f := start(t, []fake.Step{say(log.StopTools, use("a", "act", "{}"), use("b", "after", "{}"))}, act, after)
			if _, err := f.Go(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v", err)
			}
			words := f.words(t)
			if act.Runs() != 1 || after.Runs() != 0 {
				t.Errorf("they ran %d and %d times", act.Runs(), after.Runs())
			}
			sameWords(t, slices.Sorted(slices.Values(words[5:])), slices.Sorted(slices.Values([]string{
				"tool_end of entry 5, " + want, fmt.Sprintf("tool_end of call 2, skipped %q", textStopped),
			})))
			if req, err := Messages(t.Context(), f.Entries(), f.store); err != nil || req.Open != 0 {
				t.Errorf("calls are open: %+v, %v", req, err)
			}
		})
	}
}

type badKeeper struct {
	log.MemoryKeeper
	from uint64
}

func (k *badKeeper) Note(ctx context.Context, run string, seq uint64) error {
	if seq >= k.from {
		return errors.New("the keeper is away")
	}
	return k.MemoryKeeper.Note(ctx, run, seq)
}

func TestNoNoteNoRun(t *testing.T) {
	for effect, runs := range map[log.Effect]int{log.EffectOnce: 0, log.EffectRepeat: 0, log.EffectRead: 1} {
		var bench testtools.Bench
		act := bench.New("act", effect, nil)
		f := start(t, []fake.Step{say(log.StopTools, use("a", "act", "{}")), done}, act)
		f.cfg.Keeper = &badKeeper{from: 2}
		words := f.turn(t, CauseDone)
		want := fmt.Sprintf("tool_end of entry 5, error %q", textNoNote)
		if runs == 1 {
			want = `tool_end of entry 5, ok "{}"`
		}
		if act.Runs() != runs || words[4] != "tool_start of call 1, act "+string(effect) || words[5] != want {
			t.Errorf("%s ran %d times: %s", effect, act.Runs(), words[5])
		}
	}
}

func TestARunThatTheKeeperDoesNotKnowDoesNotStart(t *testing.T) {
	id := log.NewRunID()
	store, err := log.CreateFile(t.Context(), t.TempDir(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, err = Start(t.Context(), Config{Store: store, Keeper: &badKeeper{}, Door: fake.New(), MaxTokens: 1, Program: "0"},
		Create{Run: id, Model: "m", Door: "openai_chat", Task: "Go.", Limits: log.Limits{Turns: 1, Minutes: 1, ModelCalls: 1}})
	if err == nil {
		t.Error("it started")
	}
}

func TestCallsThatDoNotRun(t *testing.T) {
	for _, c := range []struct {
		name string
		stop log.Stop
		call log.Block
		want string
		end  string
	}{
		{"invalid", log.StopInvalid, use("a", "act", "{}"), textCutOff, CauseDone},
		{"length", log.StopLength, use("a", "act", `{"path":"cu`), textCutOff, CauseDone},
		{"refused", log.StopRefused, use("a", "act", "{}"), textNotRun, CauseModelRefused},
		{"window", log.StopWindow, use("a", "act", "{}"), textNotRun, CauseContextFull},
		{"paused", log.StopPaused, use("a", "act", "{}"), textNotRun, CauseDone},
		{"done", log.StopDone, use("a", "act", "{}"), textNotRun, CauseDone},
		{"an unknown tool", log.StopTools, use("a", "rm", "{}"), `There is no tool with the name "rm".`, CauseDone},
		{"no object", log.StopTools, use("a", "act", "[]"), textNoObject, CauseDone},
		{"broken arguments", log.StopTools, use("a", "act", `{"a":1,"a":2}`), textNoObject, CauseDone},
	} {
		t.Run(c.name, func(t *testing.T) {
			var bench testtools.Bench
			act := bench.New("act", log.EffectRead, nil)
			f := start(t, []fake.Step{say(c.stop, c.call), done}, act)
			words := f.turn(t, c.end)
			if want := fmt.Sprintf("tool_end of call 1, skipped %q", c.want); words[4] != want || act.Runs() != 0 {
				t.Errorf("got %s, %d runs", words[4], act.Runs())
			}
		})
	}
}

// A message that comes while the model answers stands behind that answer, and behind the results of its calls.
func TestMessageWhileTheModelAnswers(t *testing.T) {
	var bench testtools.Bench
	act := bench.New("act", log.EffectRead, nil)
	f := start(t, []fake.Step{say(log.StopTools, text("I act."), use("a", "act", "{}")), done}, act)
	id := log.NewItemID()
	f.cfg.Emit = func(e door.Event) {
		if e.Text != "I act." {
			return
		}
		item, err := log.MarshalItem(&log.User{Text: "Be quick."})
		if err != nil {
			t.Error(err)
		}
		if err := f.store.PutItem(t.Context(), id, item); err != nil {
			t.Error(err)
		}
	}
	sameWords(t, f.turn(t, CauseDone), []string{
		`start`, `user "Go."`, `model_start`,
		`assistant tools text "I act." call act {}`, `tool_start of call 1, act read`, `tool_end of entry 5, ok "{}"`,
		`user "Be quick."`, `model_start`, `assistant done text "Done."`,
	})
	// The same item once more, as after a crash between the entry and the inbox: it goes away and is no new message.
	item, _ := log.MarshalItem(&log.User{Text: "Be quick."})
	if err := f.store.PutItem(t.Context(), id, item); err != nil {
		t.Fatal(err)
	}
	n := len(f.Entries())
	if err := f.takeItems(t.Context()); err != nil || len(f.Entries()) != n {
		t.Errorf("%d entries, %v", len(f.Entries())-n, err)
	}
	if items, _ := f.store.Items(t.Context()); len(items) != 0 {
		t.Errorf("%d items wait", len(items))
	}
}

// failing refuses every append from one number on.
type failing struct {
	log.Store
	from uint64
}

func (s *failing) Append(ctx context.Context, seq uint64, e log.Entry) (log.Entry, error) {
	if seq >= s.from {
		return log.Entry{}, log.ErrConflict
	}
	return s.Store.Append(ctx, seq, e)
}

// When somebody else holds the run, the run stops at once: no tool runs whose start is not in the log.
func TestNothingRunsWithoutItsEntry(t *testing.T) {
	for from, runs := range map[uint64]int{3: 0, 4: 0, 5: 0, 6: 1, 7: 1, 8: 2} {
		var bench testtools.Bench
		act := bench.New("act", log.EffectOnce, nil)
		f := start(t, []fake.Step{say(log.StopTools, use("a", "act", "{}"), use("b", "act", "{}")), done}, act)
		f.cfg.Store = &failing{f.store, from}
		if _, err := f.Go(t.Context()); !errors.Is(err, log.ErrConflict) {
			t.Errorf("from %d: %v", from, err)
		}
		if act.Runs() != runs {
			t.Errorf("from %d: it ran %d times, want %d", from, act.Runs(), runs)
		}
		if _, err := f.Go(t.Context()); !errors.Is(err, log.ErrConflict) || act.Runs() != runs {
			t.Errorf("from %d: it went on: %v", from, err)
		}
	}
}

// failsOnce refuses one append and takes all others.
type failsOnce struct {
	log.Store
	at     uint64
	failed bool
}

func (s *failsOnce) Append(ctx context.Context, seq uint64, e log.Entry) (log.Entry, error) {
	if seq == s.at && !s.failed {
		s.failed = true
		return log.Entry{}, log.ErrBroken
	}
	return s.Store.Append(ctx, seq, e)
}

// After a failed write nobody knows what the log holds, so the run writes nothing more, also if it could.
func TestNothingIsWrittenAfterAFailure(t *testing.T) {
	var bench testtools.Bench
	act := bench.New("act", log.EffectOnce, nil)
	f := start(t, []fake.Step{say(log.StopTools, use("a", "act", "{}"), use("b", "act", "{}")), done}, act)
	f.cfg.Store = &failsOnce{Store: f.store, at: 6} // the end of the first call
	for range 2 {
		if _, err := f.Go(t.Context()); !errors.Is(err, log.ErrBroken) {
			t.Errorf("got %v", err)
		}
	}
	if words := f.words(t); act.Runs() != 1 || len(words) != 5 {
		t.Errorf("%d runs, %d entries", act.Runs(), len(words))
	}
}

// A second start of the same run fails, and leaves the run without a second task.
func TestStartTwice(t *testing.T) {
	f := start(t, []fake.Step{done})
	create := Create{Run: f.id, Model: "small", Door: "openai_chat", Task: "Go.", Limits: log.Limits{Turns: 1, Minutes: 1, ModelCalls: 1}}
	again := func() {
		if _, err := Start(t.Context(), Config{Store: f.store, Keeper: f.keeper, Door: f.model, MaxTokens: 1, Program: "0"}, create); !errors.Is(err, log.ErrConflict) {
			t.Errorf("got %v", err)
		}
	}
	again()
	want := []string{`start`, `user "Go."`, `model_start`, `assistant done text "Done."`, `end completed done`}
	f.turn(t, CauseDone)
	sameWords(t, f.words(t), want)
	again() // now the task is in the log
	if err := f.takeItems(t.Context()); err != nil {
		t.Fatal(err)
	}
	sameWords(t, f.words(t), want)
	create.Task = "Something else."
	again()
	if err := f.takeItems(t.Context()); err != nil {
		t.Fatal(err)
	}
	sameWords(t, f.words(t), want)
}

func TestAnItemThatNobodyCanRead(t *testing.T) {
	f := start(t, []fake.Step{done})
	var reports []string
	f.cfg.Report = func(s string) { reports = append(reports, s) }
	if err := f.store.PutItem(t.Context(), log.NewItemID(), []byte(`{"kind":"later"}`)); err != nil {
		t.Fatal(err)
	}
	f.turn(t, CauseDone)
	if err := f.takeItems(t.Context()); err != nil {
		t.Fatal(err)
	}
	if items, _ := f.store.Items(t.Context()); len(items) != 1 || len(reports) != 1 {
		t.Errorf("%d items wait, %d reports", len(items), len(reports))
	}
}

func TestStartNeedsUTF8(t *testing.T) {
	store := (&crashtest.Disk{}).Open(0, false)
	_, err := Start(t.Context(), Config{Store: store, Keeper: &log.MemoryKeeper{}, Door: fake.New(), MaxTokens: 1, Program: "0"},
		Create{Model: "small", Door: "openai_chat", System: []string{"\xff"}, Task: "Go.", Limits: log.Limits{Turns: 1, Minutes: 1, ModelCalls: 1}})
	if err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("got %v", err)
	}
}

func TestLongResult(t *testing.T) {
	var bench testtools.Bench
	long := "first" + strings.Repeat("\x00\xff", maxText/2) + "last"
	results := []string{long, long[:maxText]}
	act := bench.New("act", log.EffectRead, func(_ context.Context, n int, _ tool.Call) (tool.Result, error) {
		return tool.Result{Text: results[n-1]}, nil
	})
	f := start(t, []fake.Step{say(log.StopTools, use("a", "act", "{}")), say(log.StopTools, use("b", "act", "{}")), done}, act)
	f.turn(t, CauseDone)
	end := f.Entries()[5].Body.(*log.ToolEnd)
	if end.Cut == nil || end.Cut.Size != int64(len(long)) || !strings.HasPrefix(end.Text, "first") || !strings.HasSuffix(end.Text, "last") {
		t.Fatalf("got %+v", end.Cut)
	}
	if blob, err := f.store.GetBlob(t.Context(), end.Cut.Blob, 0, -1); err != nil || string(blob) != long {
		t.Errorf("the blob is another one: %v", err)
	}
	if end := f.Entries()[9].Body.(*log.ToolEnd); end.Cut != nil || end.Outcome != log.OutcomeOK {
		t.Errorf("got %+v", end.Cut)
	}
}

type named struct {
	tool.Tool
	name   string
	schema string
	effect log.Effect
}

func (n named) Name() string           { return n.name }
func (n named) Schema() jsontext.Value { return jsontext.Value(n.schema) }
func (n named) Effect() log.Effect     { return n.effect }

func TestToolsThatNoRunTakes(t *testing.T) {
	var bench testtools.Bench
	base := bench.New("x", log.EffectRead, nil)
	good := named{base, "x", "{}", log.EffectRead}
	for name, tools := range map[string][]tool.Tool{
		"no name":  {named{base, "", "{}", log.EffectRead}},
		"a space":  {named{base, "a b", "{}", log.EffectRead}},
		"twice":    {good, good},
		"schema":   {named{base, "x", "[]", log.EffectRead}},
		"no class": {named{base, "x", "{}", ""}},
	} {
		if _, err := newRun(Config{Store: &failing{}, Keeper: &log.MemoryKeeper{}, Door: fake.New(), MaxTokens: 1, Tools: tools}, testRun, "m"); err == nil {
			t.Errorf("%s: it was taken", name)
		}
	}
}
