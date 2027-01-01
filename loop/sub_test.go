package loop

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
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
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

// family holds the disks of subagents.
type family struct {
	mu    sync.Mutex
	disks map[string]*crashtest.Disk
}

func (f *family) opener(parent *crashtest.Store) func(context.Context, string) (log.Store, error) {
	return func(_ context.Context, run string) (log.Store, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.disks[run] == nil {
			f.disks[run] = &crashtest.Disk{}
		}
		return parent.Also(f.disks[run]), nil
	}
}

// logs gives the logs of the subagents that have begun, by their tasks.
func (f *family) logs(t *testing.T) map[string][]log.Entry {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]log.Entry{}
	for id, d := range f.disks {
		entries := must[[]log.Entry](t)(d.Open(0, false).Read(t.Context(), 1))
		if len(entries) == 0 {
			continue
		}
		name := id
		for _, e := range entries {
			if u, ok := e.Body.(*log.User); ok {
				name = u.Text
				break
			}
		}
		if out[name] != nil {
			t.Errorf("two subagents have the task %q", name)
		}
		out[name] = entries
	}
	return out
}

// delegate is a call that gives a task away.
func delegate(call, task string, tools ...string) log.Block {
	args := map[string]any{"task": task}
	if tools != nil {
		args["tools"] = tools
	}
	data, err := json.Marshal(args, json.Deterministic(true))
	if err != nil {
		panic(err)
	}
	return use(call, tool.AgentName, string(data))
}

// newFamily is a world in which each run finds its answers by its task. That of the root is "Go.".
func newFamily(t *testing.T, answers map[string][]fake.Step, tools ...tool.Tool) *world {
	w := newWorld(t, nil, tools...)
	w.family = &family{disks: map[string]*crashtest.Disk{}}
	w.policy.Tools.Allow = append(w.policy.Tools.Allow, tool.AgentName)
	w.model = fake.NewFunc(func(req *door.Request) fake.Step {
		task, n, last := "", 0, uint64(0)
		for _, m := range req.Messages {
			for _, b := range m.Blocks {
				if _, known := answers[b.Text]; known && task == "" {
					task = b.Text
				}
				if b.Answer != 0 && b.Answer != last {
					n, last = n+1, b.Answer
				}
			}
		}
		if n >= len(answers[task]) {
			return fake.Step{Err: fake.ErrEmpty}
		}
		return answers[task][n]
	})
	return w
}

func sayText(s string) fake.Step { return say(log.StopDone, text(s)) }

func endOf(entries []log.Entry) *log.End {
	end, _ := entries[len(entries)-1].Body.(*log.End)
	return end
}

// The program dies at each write of a tree, whichever log it goes to. No subagent is started twice, and none of their
// effects comes twice.
func TestACrashAtEachWriteOfATree(t *testing.T) {
	for k, died := 2, true; died; k++ {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		w := newFamily(t, map[string][]fake.Step{
			"Go.": {say(log.StopTools, delegate("a", "one"), delegate("b", "two")), sayText("all is done")},
			"one": {say(log.StopTools, use("a", "send", `{"n":1}`)), sayText("the first result")},
			"two": {say(log.StopTools, use("a", "send", `{"n":2}`)), sayText("the second result")},
		}, send)
		died = w.live(k/2, k%2 == 0)
		w.live(0, false)
		logs := w.family.logs(t)
		if len(logs) != 2 || len(logs["one"]) == 0 || len(logs["two"]) == 0 {
			t.Fatalf("write %d: %d subagents", k, len(logs))
		}
		for name, entries := range logs {
			if end := endOf(entries); end == nil || end.Cause != CauseDone || len(open(entries)) != 0 {
				t.Errorf("write %d: %s ends with %+v", k, name, end)
			}
		}
		seen := map[string]int{}
		for _, c := range send.Calls() {
			if seen[string(c.Args)]++; seen[string(c.Args)] > 1 {
				t.Errorf("write %d: %s was sent twice", k, c.Args)
			}
		}
		if got := all(w.request()); !strings.Contains(got, "the first result") || !strings.Contains(got, "the second result") || endOf(w.entries()).Cause != CauseDone {
			t.Errorf("write %d: the root reads %s", k, got)
		}
	}
}

func TestFourSubagentsAtOnce(t *testing.T) {
	for _, c := range []struct{ most, want int }{{0, 4}, {2, 2}, {9, 4}} {
		var mu sync.Mutex
		now, most, full := 0, 0, make(chan struct{})
		look := new(testtools.Bench).New("look", log.EffectRead, func(context.Context, int, tool.Call) (tool.Result, error) {
			mu.Lock()
			now++
			if most = max(most, now); most == c.want {
				select {
				case <-full:
				default:
					close(full)
				}
			}
			mu.Unlock()
			// Nobody goes on before as many are at work as may be, however slow the computer is.
			select {
			case <-full:
			case <-time.After(20 * time.Second):
				t.Errorf("max %d: %d never were at work at once", c.most, c.want)
			}
			time.Sleep(5 * time.Millisecond) // time for one too many
			mu.Lock()
			now--
			mu.Unlock()
			return tool.Result{}, nil
		})
		answers := map[string][]fake.Step{}
		var calls []log.Block
		for i := range 6 {
			name := fmt.Sprintf("task %d", i)
			calls = append(calls, delegate(name, name))
			for range 30 {
				answers[name] = append(answers[name], say(log.StopTools, use("a", "look", fmt.Sprintf(`{"n":%d}`, len(answers[name])))))
			}
		}
		answers["Go."] = []fake.Step{say(log.StopTools, calls...), done}
		w := newFamily(t, answers, look)
		w.policy.Subagents.Max, w.policy.Limits.ModelCalls = c.most, 23
		w.live(0, false)
		asked := 0
		for _, entries := range w.family.logs(t) {
			for _, e := range entries {
				if e.Body.Kind() == log.KindModelStart {
					asked++
				}
			}
			if end := endOf(entries); end == nil || end.Cause != CauseModelCalls {
				t.Errorf("a subagent ends with %+v", end)
			}
		}
		if asked += w.kinds(log.KindModelStart); asked != 23 || len(w.model.Calls()) != 23 || most != c.want || endOf(w.entries()).Cause != CauseModelCalls {
			t.Errorf("max %d: %d model calls, %d at once, the root ends with %+v", c.most, asked, most, endOf(w.entries()))
		}
	}
}

// The model calls of subagents count also when the run is taken up.
func TestTheCounterOfATreeTakenUp(t *testing.T) {
	w := newFamily(t, map[string][]fake.Step{
		"Go.": {say(log.StopTools, delegate("a", "one")), done, done},
		"one": {sayText("x")},
	})
	w.policy.Limits.ModelCalls = 3
	w.live(0, false)
	w.send("More.")
	w.live(0, false)
	if end := endOf(w.entries()); end.Cause != CauseModelCalls || len(w.model.Calls()) != 3 {
		t.Errorf("%d model calls, %+v", len(w.model.Calls()), end)
	}
}

func TestAStopReachesTheWholeTree(t *testing.T) {
	for _, crash := range []bool{false, true} {
		var r *Run
		var w *world
		wait := new(testtools.Bench).New("wait", log.EffectRead, func(ctx context.Context, n int, _ tool.Call) (tool.Result, error) {
			if n == 2 && !crash { // now both are at work
				w.signal(log.SignalStop)
				r.Look()
			}
			<-ctx.Done()
			return tool.Result{}, ctx.Err()
		})
		w = newFamily(t, map[string][]fake.Step{
			"Go.": {say(log.StopTools, delegate("a", "one"), delegate("b", "two"))},
			"one": {say(log.StopTools, delegate("a", "three"))},
			"two": {say(log.StopTools, use("a", "wait", `{}`))}, "three": {say(log.StopTools, use("a", "wait", `{}`))},
		}, wait)
		w.policy.Subagents.Depth = 2
		if crash { // the stop comes while no program holds the run
			for k := 1; len(w.family.logs(t)) < 3; k++ {
				w.family.disks, w.disk, w.keeper = map[string]*crashtest.Disk{}, crashtest.Disk{}, &log.MemoryKeeper{}
				store := w.disk.Open(k, false)
				r, err := w.takeUp(store)
				if err == nil {
					ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
					_, _ = r.Go(ctx)
					cancel()
				}
			}
			w.signal(log.SignalStop)
		}
		r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
		if _, err := r.Go(t.Context()); err != nil {
			t.Fatal(err)
		}
		logs := w.family.logs(t)
		logs["Go."] = w.entries()
		for name, entries := range logs {
			if end := endOf(entries); end == nil || end.Cause != CausePerson || len(open(entries)) != 0 {
				t.Errorf("crash %v: %s ends with %+v", crash, name, end)
			}
		}
		if len(logs) != 4 {
			t.Errorf("crash %v: %d logs", crash, len(logs))
		}
	}
}

func TestTheMarkInATree(t *testing.T) {
	var bench testtools.Bench
	page := bench.New("fetch", log.EffectRead, nil)
	w := newFamily(t, map[string][]fake.Step{
		"Go.":   {say(log.StopTools, delegate("a", "clean")), say(log.StopTools, delegate("a", "reads")), say(log.StopTools, delegate("a", "after")), done},
		"clean": {sayText("x")}, "after": {sayText("x")},
		"reads": {say(log.StopTools, use("a", "fetch", `{}`)), sayText("x")},
	}, page)
	w.live(0, false)
	logs := w.family.logs(t)
	if markedAt(logs["clean"]) != 0 || markedAt(logs["reads"]) == 0 || markedAt(logs["after"]) != 2 || logs["after"][1].Body.(*log.Mark).Cause != causeParent {
		t.Errorf("the marks are at %d, %d and %d", markedAt(logs["clean"]), markedAt(logs["reads"]), markedAt(logs["after"]))
	}
	at := markedAt(w.entries())
	if end, ok := w.entries()[at].Body.(*log.ToolEnd); at == 0 || !ok || end.Start != w.entries()[at-1].Body.(*log.Mark).Entry {
		t.Errorf("the mark of the root is at %d", at)
	}
}

// Each program comes one step further in the work of the subagent and dies. The root does not take that for a step that
// kills.
func TestCrashesDuringLongWorkOfASubagent(t *testing.T) {
	var steps []fake.Step
	for i := range 8 {
		steps = append(steps, say(log.StopTools, use("a", "look", fmt.Sprintf(`{"n":%d}`, i))))
	}
	for _, moves := range []bool{true, false} {
		look := new(testtools.Bench).New("look", log.EffectRead, nil)
		w := newFamily(t, map[string][]fake.Step{
			"Go.": {say(log.StopTools, delegate("a", "long")), done}, "long": append(slices.Clone(steps), sayText("long result")),
		}, look)
		now := testNow
		var mu sync.Mutex
		w.now = func() time.Time { mu.Lock(); defer mu.Unlock(); now = now.Add(time.Millisecond); return now }
		for w.family.logs(t)["long"] == nil {
			w.live(20, false)
		}
		for range 6 {
			at := 2 // it dies before the subagent has done anything
			if moves {
				at = 11
			}
			w.live(at, false)
		}
		w.live(0, false)
		want := CauseResumeLoop
		if moves {
			want = CauseDone
		}
		if end := endOf(w.entries()); end == nil || end.Cause != want {
			t.Errorf("moves %v: the root ends with %+v", moves, end)
		}
	}
}

func TestWhatASubagentMayDo(t *testing.T) {
	var bench testtools.Bench
	look, send, put := bench.New("look", log.EffectRead, nil), bench.New("send", log.EffectOnce, nil), bench.New("put", log.EffectOnce, nil)
	w := newFamily(t, map[string][]fake.Step{
		"Go.": {
			say(log.StopTools, delegate("a", "one", "look", "send"), delegate("b", "x", "nothing"), use("c", "agent", `{"task":7}`), delegate("d", "long")), done,
		},
		"one":  {say(log.StopTools, use("a", "look", `{}`), use("b", "send", `{}`), use("c", "put", `{}`), delegate("d", "deeper")), sayText("one is done")},
		"long": {{Answer: &door.Answer{Blocks: []log.Block{text("half")}, Stop: log.StopRefused, Raw: []byte("{}")}}},
	}, look, send, put)
	w.policy.Tools = policy.Tools{Allow: []string{"look", "put", "agent"}, Ask: []string{"send"}}
	w.live(0, false)
	logs := w.family.logs(t)
	texts := []string{}
	for _, e := range logs["one"] {
		if end, ok := e.Body.(*log.ToolEnd); ok {
			texts = append(texts, end.Text)
		}
	}
	slices.Sort(texts) // a read comes back after the calls that were denied
	if len(texts) != 4 || look.Runs() != 1 || texts[2] != textAskParent || !strings.Contains(texts[0], "agent") || !strings.Contains(texts[1], "put") || put.Runs()+send.Runs() != 0 {
		t.Errorf("%q", texts)
	}
	start := logs["one"][0].Body.(*log.Start)
	offered := []string{}
	for _, r := range start.Tools {
		offered = append(offered, r.Name)
	}
	if !slices.Equal(offered, []string{tool.ReadResultName, "look", "send"}) || start.Parent == nil || start.Parent.Run != w.id || start.Parent.Depth != 1 || start.Person {
		t.Errorf("%q, %+v", offered, start)
	}
	if w.kinds(log.KindAsk) != 0 || len(logs) != 2 {
		t.Errorf("%d questions, %d subagents", w.kinds(log.KindAsk), len(logs))
	}
	got := map[string]log.Outcome{}
	for _, e := range w.ends() {
		got[e.Text] = e.Outcome
	}
	if got["one is done"] != log.OutcomeOK || got[fmt.Sprintf(textNoTool, "nothing")] != log.OutcomeError || got[textNoTask] != log.OutcomeError || len(got) != 4 {
		t.Errorf("%q", got)
	}
}

func TestTheDepthOfATree(t *testing.T) {
	for depth, want := range map[int]int{0: 1, 1: 1, 2: 2, 5: 2} {
		w := newFamily(t, map[string][]fake.Step{
			"Go.": {say(log.StopTools, delegate("a", "one")), done}, "one": {say(log.StopTools, delegate("a", "two")), done},
			"two": {say(log.StopTools, delegate("a", "three")), done}, "three": {done},
		})
		w.policy.Subagents = policy.Subagents{Depth: depth, Max: 1} // one slot is enough for a chain
		w.live(0, false)
		if got := len(w.family.logs(t)); got != want || endOf(w.entries()).Cause != CauseDone {
			t.Errorf("depth %d: %d subagents, %+v", depth, got, endOf(w.entries()))
		}
	}
}

// The log of the subagent was put back to an older copy while that of the root was not.
func TestAnOlderCopyOfASubagent(t *testing.T) {
	var send *testtools.Tool
	var w *world
	for k := 1; send == nil || send.Runs() == 0; k++ {
		send = new(testtools.Bench).New("send", log.EffectOnce, nil)
		w = newFamily(t, map[string][]fake.Step{
			"Go.": {say(log.StopTools, delegate("a", "one")), done}, "one": {say(log.StopTools, use("a", "send", `{}`)), sayText("x")},
		}, send)
		if !w.live(k, true) {
			t.Fatal("no death came after the call")
		}
	}
	if len(w.family.disks) != 1 {
		t.Fatalf("%d subagents", len(w.family.disks))
	}
	for _, d := range w.family.disks {
		d.Cut(3)
	}
	w.live(0, false)
	end := w.ends()
	if len(end) != 1 || end[0].Outcome != log.OutcomeUnknown || end[0].Text != ends[CauseOlderCopy].Sentence || send.Runs() != 1 {
		t.Errorf("%+v, sent %d times", *end[0], send.Runs())
	}
}

// A program that stops in order leaves the call open, and the next one goes on with the subagent.
func TestALeaveKeepsTheSubagent(t *testing.T) {
	look := new(testtools.Bench)
	ctx, leave := context.WithCancel(t.Context())
	tool1 := look.New("look", log.EffectRead, func(ctx context.Context, n int, _ tool.Call) (tool.Result, error) {
		if n == 1 {
			leave()
			<-ctx.Done()
			return tool.Result{}, ctx.Err()
		}
		return tool.Result{}, nil
	})
	w := newFamily(t, map[string][]fake.Step{
		"Go.": {say(log.StopTools, delegate("a", "one")), done},
		"one": {say(log.StopTools, use("a", "look", `{}`)), sayText("the result")},
	}, tool1)
	r := must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if _, err := r.Go(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	w.live(0, false)
	if end := w.ends(); len(end) != 1 || end[0].Text != "the result" || len(w.family.logs(t)) != 1 {
		t.Errorf("%+v", end)
	}
}

// The running time is that of the whole tree.
func TestTheTimeOfATree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		look := new(testtools.Bench).New("look", log.EffectRead, func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Second):
			}
			return tool.Result{}, ctx.Err()
		})
		steps := []fake.Step{}
		for i := range 9 {
			steps = append(steps, say(log.StopTools, use("a", "look", fmt.Sprintf(`{"n":%d}`, i))))
		}
		w := newFamily(t, map[string][]fake.Step{"Go.": {steps[0], say(log.StopTools, delegate("a", "one"))}, "one": steps}, look)
		w.now, w.policy.Limits.Minutes = time.Now, 2
		began := time.Now()
		w.live(0, false)
		one := endOf(w.family.logs(t)["one"])
		if root := endOf(w.entries()); root == nil || root.Cause != CauseMinutes || one == nil || one.Cause != CauseMinutes || time.Since(began) > 131*time.Second {
			t.Errorf("after %s: %+v and %+v", time.Since(began), root, one)
		}
	})
}

// The computer sleeps while a subagent works. Its call stays open, and it goes on.
func TestASleepDuringTheWorkOfASubagent(t *testing.T) {
	var r *Run
	var mu sync.Mutex
	now := testNow
	look := new(testtools.Bench).New("look", log.EffectRead, func(ctx context.Context, n int, _ tool.Call) (tool.Result, error) {
		if n == 1 {
			mu.Lock()
			now = now.Add(time.Hour)
			mu.Unlock()
			r.Look()
			<-ctx.Done()
		}
		return tool.Result{}, ctx.Err()
	})
	w := newFamily(t, map[string][]fake.Step{
		"Go.": {say(log.StopTools, delegate("a", "one")), done}, "one": {say(log.StopTools, use("a", "look", `{}`)), sayText("the result")},
	}, look)
	w.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if _, err := r.Go(t.Context()); err != nil {
		t.Fatal(err)
	}
	if end := w.ends(); len(end) != 1 || end[0].Text != "the result" || endOf(w.entries()).Cause != CauseDone || len(w.family.logs(t)) != 1 {
		t.Errorf("%+v, %+v", end, endOf(w.entries()))
	}
}
