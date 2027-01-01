package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop/crashtest"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

// world is what outlives a program: the disk, the keeper, the model and what the tools have done.
type world struct {
	t      *testing.T
	id     string
	disk   crashtest.Disk
	keeper log.HeadKeeper
	model  *fake.Model
	tools  []tool.Tool
	now    func() time.Time
	person bool
	policy policy.Policy
	asker  Asker
	anew   *Anew
	family *family // the disks of subagents. nil for a run without them
}

// allowing is a policy that lets the models of the tests and the given tools through.
func allowing(tools ...tool.Tool) policy.Policy {
	p := policy.Policy{Model: policy.Model{Allow: []string{"small", "m"}}}
	for _, t := range tools {
		p.Tools.Allow = append(p.Tools.Allow, t.Name())
	}
	return p
}

var testNow = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

// newWorld has a model that gives the answers one after the other. It finds its place in the request alone.
func newWorld(t *testing.T, answers []fake.Step, tools ...tool.Tool) *world {
	return &world{
		t: t, id: log.NewRunID(), keeper: &log.MemoryKeeper{}, tools: tools, person: true, policy: allowing(tools...),
		now: func() time.Time { return testNow },
		model: fake.NewFunc(func(req *door.Request) fake.Step {
			n := uint64(0)
			last := uint64(0)
			for _, m := range req.Messages {
				for _, b := range m.Blocks {
					if b.Answer != 0 && b.Answer != last {
						n, last = n+1, b.Answer
					}
				}
			}
			if n >= uint64(len(answers)) {
				return fake.Step{Err: fake.ErrEmpty}
			}
			return answers[n]
		}),
	}
}

func (w *world) config(store log.Store) Config {
	cfg := Config{Store: store, Keeper: w.keeper, Door: w.model, Tools: w.tools, Program: "0.0.0", MaxTokens: 100, Now: w.now, Policy: w.policy, Asker: w.asker}
	if w.family != nil {
		cfg.Subs = w.family.opener(store.(*crashtest.Store))
	}
	return cfg
}

func (w *world) start(store log.Store) (*Run, error) {
	return Start(w.t.Context(), w.config(store), Create{
		Run: w.id, Model: "small", Door: "anthropic_messages", System: []string{"Be short."}, Task: "Go.", Person: w.person,
		Limits: log.Limits{Turns: 50, Minutes: 30, ModelCalls: 300},
	})
}

// takeUp does what a program does that finds the run after a crash.
func (w *world) takeUp(store log.Store) (*Run, error) {
	r, err := Resume(w.t.Context(), w.config(store), ResumeOptions{Anew: w.anew})
	if errors.Is(err, ErrNoRun) {
		return w.start(store)
	}
	return r, err
}

func (w *world) entries() []log.Entry {
	w.t.Helper()
	entries, err := w.disk.Open(0, false).Read(w.t.Context(), 1)
	if err != nil {
		w.t.Fatal(err)
	}
	return entries
}

func (w *world) send(text string) {
	w.t.Helper()
	item, err := log.MarshalItem(&log.User{Text: text})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.disk.Open(0, false).PutItem(w.t.Context(), log.NewItemID(), item); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) request() *door.Request {
	w.t.Helper()
	req, err := Messages(w.t.Context(), w.entries(), w.disk.Open(0, false))
	if err != nil {
		w.t.Fatal(err)
	}
	return req
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// Whatever write kills the program, and whatever write kills it again while it takes the run up, the run comes to its
// end, and no once tool acts twice for one call.
func TestACrashAtEachWrite(t *testing.T) {
	for _, c := range []struct {
		name   string
		twice  bool
		script []fake.Step
	}{
		{"one of each", true, []fake.Step{
			say(log.StopTools, use("a", "look", `{"n":1}`), use("b", "send", `{"n":2}`), use("c", "put", `{"n":3}`)), done,
		}},
		{"three turns", false, []fake.Step{
			say(log.StopTools, use("a", "send", `{"n":1}`)),
			say(log.StopTools, use("a", "send", `{"n":2}`), use("b", "send", `{"n":3}`)),
			say(log.StopTools, use("c", "put", `{"n":4}`), use("d", "look", `{"n":5}`), use("e", "look", `{"n":6}`)), done,
		}},
		{"an answer that is cut off", true, []fake.Step{
			say(log.StopLength, use("a", "send", `{"n":1}`), use("b", "send", `{"n":`)), done,
		}},
	} {
		for _, kept := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, kept %v", c.name, kept), func(t *testing.T) {
				for k, died := 1, true; died; k++ {
					for second, again := 1, true; again; second++ {
						var bench testtools.Bench
						look, send, put := bench.New("look", log.EffectRead, nil), bench.New("send", log.EffectOnce, nil), bench.New("put", log.EffectRepeat, nil)
						w := newWorld(t, c.script, look, send, put)
						died = w.live(k, kept)
						again = died && c.twice && w.live(second, kept)
						if w.live(0, false) {
							t.Fatal("a store died by itself")
						}
						check(t, w, fmt.Sprintf("%d and %d", k, second), send, put)
					}
				}
			})
		}
	}
}

// live takes the run up, or begins it, and lets it go on until it has nothing to do or the write with the number at
// kills it. It says whether that happened.
func (w *world) live(at int, kept bool) (died bool) {
	w.t.Helper()
	store := w.disk.Open(at, kept)
	r, err := w.takeUp(store)
	if err == nil {
		_, err = r.Go(w.t.Context())
	}
	if store.Dead() != errors.Is(err, crashtest.ErrDead) || (err == nil) == store.Dead() {
		w.t.Fatalf("write %d: dead %v and %v", at, store.Dead(), err)
	}
	return store.Dead()
}

func check(t *testing.T, w *world, k string, once, repeat *testtools.Tool) {
	t.Helper()
	runs := map[string]int{}
	for _, c := range once.Calls() {
		if runs[string(c.Args)]++; runs[string(c.Args)] > 1 {
			t.Errorf("write %s: %s was sent twice", k, c.Args)
		}
	}
	names := map[string]string{}
	for _, c := range repeat.Calls() {
		if old, ok := names[string(c.Args)]; ok && old != c.Name {
			t.Errorf("write %s: a repeat call has the names %s and %s", k, old, c.Name)
		}
		names[string(c.Args)] = c.Name
	}
	entries := w.entries()
	unknown := 0
	for _, e := range entries {
		if end, ok := e.Body.(*log.ToolEnd); ok && end.Outcome == log.OutcomeUnknown {
			unknown++
		}
	}
	req := w.request()
	told := 0
	for _, m := range req.Messages {
		for _, b := range m.Blocks {
			if b.Type == door.BlockToolResult && b.Text == textCrashed && b.IsError {
				told++
			}
		}
	}
	if req.Open != 0 || told != unknown || unknown > 2 {
		t.Errorf("write %s: %d calls are open, %d are unknown, the model is told of %d", k, req.Open, unknown, told)
	}
	if n := len(open(entries)); n != 0 {
		t.Errorf("write %s: %d entries are open", k, n)
	}
	ends, started := 0, 0
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.End:
			ends++
		case *log.ModelStart:
			if started++; body.Call != started {
				t.Errorf("write %s: model call %d has the number %d", k, started, body.Call)
			}
		}
	}
	if _, ok := entries[len(entries)-1].Body.(*log.End); !ok || ends != 1 {
		t.Errorf("write %s: %d ends, the last entry is %s", k, ends, entries[len(entries)-1].Body.Kind())
	}
}

// A once call whose end was not kept is not run again, and the model is told.
func TestAOnceCallThatWasCutOff(t *testing.T) {
	var bench testtools.Bench
	send := bench.New("send", log.EffectOnce, nil)
	w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "send", "{}")), done}, send)
	r := must[*Run](t)(w.start(w.disk.Open(0, false)))
	r.cfg.Store = &failsOnce{Store: r.cfg.Store, at: 6}
	if _, err := r.Go(t.Context()); !errors.Is(err, log.ErrBroken) {
		t.Fatal(err)
	}
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if _, err := r.Go(t.Context()); err != nil {
		t.Fatal(err)
	}
	sameWords(t, neutral(w.entries()), []string{
		`start`, `user "Go."`, `model_start`, `assistant tools call send {}`, `tool_start of call 1, send once`,
		`resume`, fmt.Sprintf("tool_end of entry 5, unknown %q", textCrashed), `model_start`, `assistant done text "Done."`, `end completed done`,
	})
	if open := w.entries()[5].Body.(*log.Resume).Open; !slices.Equal(open, []uint64{5}) || send.Runs() != 1 {
		t.Errorf("open %v, %d runs", open, send.Runs())
	}
}

// A tool that is gone or has another class does not take up a call that began.
func TestACallWhoseToolHasChanged(t *testing.T) {
	for began, want := range map[log.Effect]string{log.EffectRead: "interrupted", log.EffectRepeat: "unknown"} {
		for _, now := range []log.Effect{log.EffectOnce, ""} {
			var bench testtools.Bench
			w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "act", "{}")), done}, bench.New("act", began, nil))
			r := must[*Run](t)(w.start(w.disk.Open(0, false)))
			r.cfg.Store = &failsOnce{Store: r.cfg.Store, at: 6}
			_, _ = r.Go(t.Context())
			act := bench.New("act", now, nil)
			w.tools = nil
			if now != "" {
				w.tools = []tool.Tool{act}
			}
			r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
			if _, err := r.Go(t.Context()); err != nil {
				t.Fatal(err)
			}
			if words := neutral(w.entries()); !strings.HasPrefix(words[6], "tool_end of entry 5, "+want) || act.Runs() != 0 {
				t.Errorf("%s, now %q: %s, %d runs", began, now, words[6], act.Runs())
			}
		}
	}
}

func TestAModelCallThatKillsTheProgram(t *testing.T) {
	kills := errors.New("killed")
	w := newWorld(t, nil)
	w.model = fake.NewFunc(func(*door.Request) fake.Step { return fake.Step{Err: kills} })
	r := must[*Run](t)(w.start(w.disk.Open(0, false)))
	die := func(times int) {
		t.Helper()
		for range times {
			if _, err := r.Go(t.Context()); !errors.Is(err, kills) {
				t.Fatalf("%v after %v", err, neutral(w.entries()))
			}
			r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
		}
	}
	die(3)
	if end := r.Ended(); end == nil || end.Cause != CauseResumeLoop || end.Result != log.ResultFailed {
		t.Fatalf("the end is %+v", end)
	}
	if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseResumeLoop {
		t.Errorf("an ended run went on: %v, %v", end, err)
	}
	// A message opens it again, and the count begins anew.
	w.send("Try again.")
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	die(2)
	w.send("And again.")
	die(3)
	if r.Ended() == nil {
		t.Error("it did not end again")
	}
	calls := 0
	for _, e := range w.entries() {
		if m, ok := e.Body.(*log.ModelStart); ok {
			if calls++; m.Call != calls {
				t.Errorf("call %d has the number %d", calls, m.Call)
			}
		}
	}
}

func TestTwoHolders(t *testing.T) {
	var bench testtools.Bench
	send := bench.New("send", log.EffectOnce, nil)
	w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "send", "{}")), done}, send)
	first := must[*Run](t)(w.start(w.disk.Open(0, false)))
	second := must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if _, err := first.Go(t.Context()); !errors.Is(err, log.ErrConflict) || send.Runs() != 0 {
		t.Errorf("the first holder: %v, %d runs", err, send.Runs())
	}
	if _, err := second.Go(t.Context()); err != nil || send.Runs() != 1 {
		t.Errorf("the second holder: %v, %d runs", err, send.Runs())
	}
}

// A run that waits for a message is not taken up at all, however often it is opened.
func TestARunThatWaits(t *testing.T) {
	w := newWorld(t, []fake.Step{done, say(log.StopDone, text("Again."))})
	r := must[*Run](t)(w.start(w.disk.Open(0, false)))
	must[*log.End](t)(r.Go(t.Context()))
	n := len(w.entries())
	for range 5 {
		r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
		if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseDone {
			t.Errorf("got %v, %v", end, err)
		}
	}
	if len(w.entries()) != n {
		t.Errorf("it wrote %d entries", len(w.entries())-n)
	}
	w.send("More.")
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseDone {
		t.Errorf("got %v, %v", end, err)
	}
}

// send is run once; then the log is put back to where nothing of that is known.
func olderWorld(t *testing.T, cut int) (*world, *testtools.Tool) {
	t.Helper()
	bench := &testtools.Bench{}
	send := bench.New("send", log.EffectOnce, nil)
	w := newWorld(t, []fake.Step{
		say(log.StopTools, use("a", "send", "{}")), done, say(log.StopDone, text("I looked.")),
	}, send)
	r := must[*Run](t)(w.start(w.disk.Open(0, false)))
	must[*log.End](t)(r.Go(t.Context()))
	if send.Runs() != 1 {
		t.Fatal("the tool did not run")
	}
	w.disk.Cut(cut)
	return w, send
}

func TestAnOlderCopy(t *testing.T) {
	stranger := &log.MemoryKeeper{} // knows no run
	for _, c := range []struct {
		name   string
		cut    int
		keeper log.HeadKeeper // nil is the one that was there
		opt    ResumeOptions
	}{
		{"before the answer", 3, nil, ResumeOptions{}},
		{"before the call began", 4, nil, ResumeOptions{}},
		{"a keeper that knows nothing", 4, stranger, ResumeOptions{}},
		{"a run that had ended", 9, stranger, ResumeOptions{}},
		{"both were put back", 4, &log.MemoryKeeper{}, ResumeOptions{RestoredBefore: testNow.Add(time.Hour)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, send := olderWorld(t, min(c.cut, 8))
			if c.keeper != nil {
				w.keeper = c.keeper
			}
			if !c.opt.RestoredBefore.IsZero() {
				_ = w.keeper.Note(t.Context(), w.id, 1)
			}
			before := w.request()
			n := len(w.entries())
			w.send("This came before the end.")
			w.now = func() time.Time { return testNow.Add(2 * time.Hour) }

			r := must[*Run](t)(Resume(t.Context(), w.config(w.disk.Open(0, false)), c.opt))
			if end := r.Ended(); end == nil || end.Cause != CauseOlderCopy || end.Result != log.ResultFailed {
				t.Fatalf("the end is %+v", end)
			}
			if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseOlderCopy || send.Runs() != 1 {
				t.Errorf("it went on: %v, %d runs", err, send.Runs())
			}
			resume := w.entries()[n].Body.(*log.Resume)
			if resume.OlderCopy == nil || resume.OlderCopy.Log != uint64(n) || resume.OlderCopy.Accepted {
				t.Errorf("the entry says %+v", resume.OlderCopy)
			}
			if n == 4 {
				if words := neutral(w.entries()); words[5] != fmt.Sprintf("tool_end of call 1, skipped %q", textOlder) {
					t.Errorf("the call ended as %s", words[5])
				}
			}

			w.send("Go on with it.")
			r = must[*Run](t)(Resume(t.Context(), w.config(w.disk.Open(0, false)), c.opt))
			if err := r.takeItems(t.Context()); err != nil {
				t.Fatal(err)
			}
			after := w.request()
			last := after.Messages[len(after.Messages)-1].Blocks
			if len(last) < 2 || last[len(last)-2].Text != olderCopy || last[len(last)-1].Text != "Go on with it." {
				t.Errorf("the request ends with %+v", last)
			}
			old, _ := before.Bytes()
			grown, _ := after.Bytes()
			if !strings.HasPrefix(string(grown), string(old)) {
				t.Errorf("the request has changed:\n%s\nwas\n%s", grown, old)
			}

			// The same copy is not refused twice.
			r = must[*Run](t)(Resume(t.Context(), w.config(w.disk.Open(0, false)), c.opt))
			if r.Ended() != nil {
				t.Fatalf("it was refused again")
			}
			if _, err := r.Go(t.Context()); err != nil && !errors.Is(err, fake.ErrEmpty) {
				t.Error(err)
			}
			// What the model asks for from now on is a new call.
			if n == 4 && send.Runs() != 1 {
				t.Errorf("the tool ran %d times", send.Runs())
			}
		})
	}
}

// A run whose log was lost altogether does not begin again.
func TestALogThatIsGone(t *testing.T) {
	w, send := olderWorld(t, 0)
	if _, err := w.takeUp(w.disk.Open(0, false)); !errors.Is(err, ErrLogLost) || len(w.entries()) != 0 || send.Runs() != 1 {
		t.Errorf("got %v, %d entries", err, len(w.entries()))
	}
}

// A run that has ended is checked too, before its waiting message is taken.
func TestAnOlderCopyOfARunThatHadEnded(t *testing.T) {
	w := newWorld(t, []fake.Step{done})
	r := must[*Run](t)(w.start(w.disk.Open(0, false)))
	must[*log.End](t)(r.Go(t.Context()))
	if err := r.end(t.Context(), CauseResumeLoop, textGivenUp); err != nil {
		t.Fatal(err)
	}
	_ = w.keeper.Note(t.Context(), w.id, 9)
	w.send("More.")
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if _, err := r.Go(t.Context()); err != nil || !r.refused() {
		t.Errorf("got %v, %v", err, neutral(w.entries()))
	}
}

// A question whose call was closed is no longer open, so a run that only waits is not taken up.
func TestAQuestionWhoseCallIsClosed(t *testing.T) {
	w, _ := olderWorld(t, 4)
	ask := &log.Ask{Ask: log.NewAskID(), For: log.CallRef{Answer: 4}, Tool: "send", Touches: "It sends."}
	if _, err := w.disk.Open(0, false).Append(t.Context(), 5, log.NewEntry(testNow, ask)); err != nil {
		t.Fatal(err)
	}
	if got := open(w.entries()); !slices.Equal(got, []uint64{5}) {
		t.Errorf("open %v", got)
	}
	_ = w.keeper.Note(t.Context(), w.id, 9)
	must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	w.send("Yes.")
	w.live(0, false)
	n := len(w.entries())
	for range 5 {
		w.live(0, false)
	}
	if got := open(w.entries()); len(got) != 0 || len(w.entries()) != n {
		t.Errorf("open %v, %d new entries", got, len(w.entries())-n)
	}
}

// slowKeeper takes an hour for its answer once it is told to.
type slowKeeper struct {
	log.MemoryKeeper
	slow bool
}

func (k *slowKeeper) Last(ctx context.Context, run string) (uint64, bool, error) {
	if k.slow {
		k.slow = false
		select {
		case <-ctx.Done():
			return 0, false, ctx.Err()
		case <-time.After(time.Hour):
		}
	}
	return k.MemoryKeeper.Last(ctx, run)
}

// The process sleeps while a person's yes is taken. The model still hears that this is an older copy.
func TestASleepWhileAnOlderCopyIsAccepted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, send := olderWorld(t, 4)
		keeper := &slowKeeper{}
		_ = keeper.Note(t.Context(), w.id, 9)
		w.keeper = keeper
		began := time.Now()
		w.now = func() time.Time {
			now := time.Now()
			if now.Sub(began) > 5*time.Minute {
				now = now.Add(time.Hour)
			}
			return now
		}
		r := must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
		w.send("Yes.")
		keeper.slow = true
		if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseDone || time.Since(began) < 5*time.Minute {
			t.Fatalf("got %v, %v after %v", end, err, time.Since(began))
		}
		sent, _ := w.request().Bytes()
		if !strings.Contains(string(sent), olderCopy) || send.Runs() != 1 || neutral(w.entries())[8] != `user "Yes."` {
			t.Errorf("%d runs, %v", send.Runs(), neutral(w.entries()))
		}
	})
}

// A program that dies while it refuses or while the person accepts goes on with just that.
func TestACrashWhileAnOlderCopyIsRefused(t *testing.T) {
	for _, kept := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			w, send := olderWorld(t, 4)
			w.send("Too early.")
			store := w.disk.Open(k, kept)
			_, err := w.takeUp(store)
			died = store.Dead()
			if died != (err != nil) {
				t.Fatalf("write %d: dead %v and %v", k, died, err)
			}
			r := must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
			if !r.refused() {
				t.Fatalf("write %d: not refused: %v", k, neutral(w.entries()))
			}
			if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseOlderCopy || send.Runs() != 1 {
				t.Errorf("write %d: %v, %d runs", k, err, send.Runs())
			}
		}
		for k, died := 1, true; died; k++ {
			w, send := olderWorld(t, 4)
			must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
			w.send("Yes.")
			store := w.disk.Open(k, kept)
			r := must[*Run](t)(w.takeUp(store))
			_, err := r.Go(t.Context())
			died = store.Dead()
			if died != errors.Is(err, crashtest.ErrDead) {
				t.Fatalf("write %d: dead %v and %v", k, died, err)
			}
			if died {
				r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
				if _, err := r.Go(t.Context()); err != nil {
					t.Fatalf("write %d: %v", k, err)
				}
			}
			words := strings.Join(neutral(w.entries()), "\n")
			if strings.Count(words, `user "Yes."`) != 1 || strings.Count(words, "end failed older_copy") != 1 || send.Runs() != 1 || r.refused() {
				t.Errorf("write %d: %d runs\n%s", k, send.Runs(), words)
			}
		}
	}
}

// Without a person an older copy stays ended, whatever is sent.
func TestAnOlderCopyWithoutAPerson(t *testing.T) {
	bench := &testtools.Bench{}
	w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "send", "{}")), done}, bench.New("send", log.EffectOnce, nil))
	w.person = false
	r := must[*Run](t)(w.start(w.disk.Open(0, false)))
	must[*log.End](t)(r.Go(t.Context()))
	w.disk.Cut(4)
	must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	w.send("Go on.")
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if _, err := r.Go(t.Context()); err != nil || !r.refused() {
		t.Errorf("got %v", err)
	}
}

type silentKeeper struct{ log.MemoryKeeper }

func (*silentKeeper) Last(context.Context, string) (uint64, bool, error) {
	return 0, false, errors.New("the keeper is away")
}

func TestNothingIsTakenUpWithoutTheKeeper(t *testing.T) {
	w, send := olderWorld(t, 4)
	w.keeper = &silentKeeper{}
	if _, err := w.takeUp(w.disk.Open(0, false)); err == nil || len(w.entries()) != 4 || send.Runs() != 1 {
		t.Errorf("got %v, %d entries", err, len(w.entries()))
	}
}

// Both clocks of this test are those of synctest, and the jump is added to the time of day.
func TestAProcessThatSlept(t *testing.T) {
	for _, jump := range []time.Duration{0, time.Hour} {
		t.Run(jump.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var bench testtools.Bench
				began := time.Now()
				send := bench.New("send", log.EffectOnce, func(ctx context.Context, n int, _ tool.Call) (tool.Result, error) {
					select {
					case <-time.After(20 * time.Minute / time.Duration(n*n)): // both together stay inside the running time
						return tool.Result{Text: "sent"}, nil
					case <-ctx.Done():
						return tool.Result{}, ctx.Err()
					}
				})
				w := newWorld(t, []fake.Step{say(log.StopTools, use("a", "send", "{}"), use("b", "send", "{}")), done}, send)
				w.now = func() time.Time {
					now := time.Now()
					if now.Sub(began) > 5*time.Minute {
						now = now.Add(jump)
					}
					return now
				}
				r := must[*Run](t)(w.start(w.disk.Open(0, false)))
				if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseDone {
					t.Fatalf("got %v, %v", end, err)
				}
				words := neutral(w.entries())
				if jump == 0 {
					if send.Runs() != 2 || slices.Contains(words, "resume") {
						t.Errorf("%d runs\n%s", send.Runs(), strings.Join(words, "\n"))
					}
					return
				}
				sameWords(t, words[4:], []string{
					`tool_start of call 1, send once`, fmt.Sprintf("tool_end of entry 5, unknown %q", textUnknown),
					fmt.Sprintf("tool_end of call 2, skipped %q", textStopped), `resume`, `model_start`, `assistant done text "Done."`, `end completed done`,
				})
				resume := w.entries()[7].Body.(*log.Resume)
				if resume.Slept != 3610 || len(resume.Open) != 0 || send.Runs() != 1 {
					t.Errorf("slept %d seconds, open %v, %d runs", resume.Slept, resume.Open, send.Runs())
				}
				if n := r.resumes(time.Time{}); n != 0 {
					t.Errorf("it counts %d take-ups", n)
				}
			})
		})
	}
}

// A run of a program that builds the requests in another form goes on in this one, also when it only waited.
func TestAnotherForm(t *testing.T) {
	w := newWorld(t, []fake.Step{done, say(log.StopDone, text("Again."))})
	r := must[*Run](t)(w.start(w.disk.Open(0, false)))
	must[*log.End](t)(r.Go(t.Context()))
	entries := w.entries()
	entries[0].Body.(*log.Start).Fmt = Fmt + 1
	for _, n := range []int{1, len(entries)} {
		w.disk.Cut(0)
		for i, e := range entries[:n] {
			if _, err := w.disk.Open(0, false).Append(t.Context(), uint64(i+1), log.NewEntry(testNow, e.Body)); err != nil {
				t.Fatal(err)
			}
		}
		w.send("More.")
		r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
		if end, err := r.Go(t.Context()); err != nil || end.Cause != CauseDone {
			t.Fatalf("with %d entries: %v, %v", n, end, err)
		}
		retries := 0
		for _, e := range w.entries() {
			if retry, ok := e.Body.(*log.Retry); ok && retry.Fmt == Fmt {
				retries++
			}
		}
		if retries != 1 {
			t.Errorf("with %d entries: %v", n, neutral(w.entries()))
		}
	}
}

// deafKeeper takes no note.
type deafKeeper struct{ log.HeadKeeper }

func (deafKeeper) Note(context.Context, string, uint64) error {
	return errors.New("the keeper is away")
}

// A person's yes to an older copy is not lost when the keeper cannot take it, and a second older copy is seen again as
// soon as the run has passed the number that was accepted.
func TestAYesThatTheKeeperMustHear(t *testing.T) {
	w, send := olderWorld(t, 4)
	keeper := &log.MemoryKeeper{} // does not know the run
	w.keeper = keeper
	must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	w.send("Yes.")
	w.keeper = deafKeeper{keeper}
	n := len(w.entries())
	r := must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if _, err := r.Go(t.Context()); err == nil || len(w.entries()) != n {
		t.Fatalf("it went on without the keeper: %v, %v", err, neutral(w.entries()))
	}
	w.keeper = keeper
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	must[*log.End](t)(r.Go(t.Context()))
	if send.Runs() != 1 || r.refused() {
		t.Errorf("%d runs, %v", send.Runs(), neutral(w.entries()))
	}
	// The run goes far beyond the entry of the yes, and then the log is put back to just that entry.
	_ = keeper.Note(t.Context(), w.id, 100)
	w.disk.Cut(n + 1)
	if r = must[*Run](t)(w.takeUp(w.disk.Open(0, false))); !r.refused() {
		t.Errorf("the second older copy was not seen: %v", neutral(w.entries()))
	}
}
