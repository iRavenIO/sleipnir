package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/queue"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/internal/cred"
	"github.com/iRavenIO/sleipnir/internal/live"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/internal/trace"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/loop/crashtest"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

var errAway = errors.New("it is away")

// table stands for the database.
type table struct {
	log.MemoryKeeper
	mu      sync.Mutex
	rows    map[string]*row
	away    bool
	settled int
	before  func() // it runs before a run is left
}

type row struct {
	runs.Outcome
	holder     string
	told       int64
	credential bool
	untold     string
	seq        uint64
}

func (t *table) fault() error {
	if t.away {
		return errAway
	}
	return nil
}

func (t *table) set(away bool) { t.mu.Lock(); t.away = away; t.mu.Unlock() }

func (t *table) Note(ctx context.Context, run string, seq uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.away {
		return errAway
	}
	return t.MemoryKeeper.Note(ctx, run, seq)
}

func (t *table) Due(context.Context, int) (out []string, _ error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, r := range t.rows {
		if (r.State == runs.Queued || r.State == runs.Waiting) && !r.Due.After(time.Now()) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, t.fault()
}

func (t *table) Begun(_ context.Context, after string, _ int) (out []string, _ error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, r := range t.rows {
		if r.State == runs.Running && id > after {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, t.fault()
}

func (t *table) Take(_ context.Context, id, holder string) (runs.Taken, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.rows[id]
	if t.away || r.State == runs.Ended {
		return runs.Taken{}, false, t.fault()
	}
	r.State, r.holder = runs.Running, holder
	return runs.Taken{User: "usr_1", Told: r.told, Seq: r.seq}, true, nil
}

func (t *table) Settle(_ context.Context, id, holder string, told int64, o runs.Outcome) (int64, error) {
	if t.before != nil {
		t.before()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.away {
		return 0, errAway
	}
	r := t.rows[id]
	if r.holder == holder && told != r.told && o.State != runs.Queued {
		return r.told, nil
	}
	if r.holder == holder {
		r.Outcome, r.holder, r.untold = o, "", holder
		t.settled++
	}
	return 0, nil
}

func (t *table) Untold(context.Context, int) (out []runs.Untold, _ error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, r := range t.rows {
		if r.untold != "" {
			out = append(out, runs.Untold{ID: id, User: "usr_1", Holder: r.untold, Seq: r.seq})
		}
	}
	return out, t.fault()
}

func (t *table) Told(_ context.Context, id, holder string, seq uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.rows[id]; !t.away {
		if r.seq = max(r.seq, seq); r.untold == holder {
			r.untold = ""
		}
	}
	return t.fault()
}

func (t *table) Over(context.Context, int) (out []runs.Over, _ error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, r := range t.rows {
		if r.State == runs.Ended && r.credential {
			out = append(out, runs.Over{ID: id})
		}
	}
	return out, t.fault()
}

func (t *table) DropCredential(_ context.Context, o runs.Over) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rows[o.ID].credential = false
	return t.fault()
}

func (t *table) row(id string) runs.Outcome {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.rows[id].Outcome
}

// leases stand for the cache.
type leases struct {
	cache.Client
	mu    sync.Mutex
	held  map[string]string
	ends  map[string]time.Time
	away  bool
	blind bool // it gives a lease to everybody
}

func (l *leases) SetNX(_ context.Context, key, value string, life time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.away {
		return false, errAway
	}
	if l.held[key] != "" && time.Now().Before(l.ends[key]) && !l.blind {
		return false, nil
	}
	l.held[key], l.ends[key] = value, time.Now().Add(life)
	return true, nil
}

// Run does what cache.IfSame does.
func (l *leases) Run(_ context.Context, _ *cache.Script, keys []string, args ...any) (any, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.away {
		return nil, errAway
	}
	key := keys[0]
	if l.blind {
		return int64(1), nil
	}
	if l.held[key] != args[0] || !time.Now().Before(l.ends[key]) {
		return int64(0), nil
	}
	life := time.Duration(args[1].(int64)) * time.Millisecond
	l.ends[key] = time.Now().Add(life)
	return int64(1), nil
}

func (l *leases) change(f func()) { l.mu.Lock(); f(); l.mu.Unlock() }

// wakes stand for the queue.
type wakes struct {
	mu   sync.Mutex
	hear []func(queue.Message)
	told []live.News
	away bool
	kept map[string]string // the events of runs by their ids
}

func (w *wakes) Follow(_ context.Context, _ string, h func(queue.Message)) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.hear = append(w.hear, h)
	return nil
}

func (w *wakes) PublishPlain(_ context.Context, _ string, data any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.told = append(w.told, data.(live.News))
	return errAway // a run does not care
}

func (w *wakes) PublishAs(_ context.Context, subject, id string, _ queue.Actor, data any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.away {
		return errAway
	}
	d := data.(map[string]string)
	if w.kept == nil {
		w.kept = map[string]string{}
	}
	w.kept[id] = subject + " " + d["state"] + d["how"] + d["kind"]
	return nil
}

func (w *wakes) events() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(slices.Sorted(maps.Values(w.kept)), ", ")
}

func (w *wakes) setAway(away bool) { w.mu.Lock(); w.away = away; w.mu.Unlock() }

func (w *wakes) wake(id string) {
	data, _ := json.Marshal(map[string]string{"run": id})
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, h := range w.hear {
		h(queue.Message{Data: data})
	}
}

type world struct {
	t      *testing.T
	table  *table
	leases *leases
	wakes  *wakes
	disks  map[string]*crashtest.Disk
	tools  []tool.Tool
	policy policy.Policy
	away   bool     // the object store
	gone   []string // the runs whose credential was ended
	noEnd  error    // why none can be ended
	mu     sync.Mutex
	copies sync.WaitGroup
}

func newWorld(t *testing.T, tools ...tool.Tool) *world {
	w := &world{t: t, table: &table{rows: map[string]*row{}}, wakes: &wakes{}, disks: map[string]*crashtest.Disk{}, tools: tools,
		leases: &leases{held: map[string]string{}, ends: map[string]time.Time{}}}
	w.policy.Model.Allow = []string{"small"}
	for _, tl := range tools {
		w.policy.Tools.Allow = append(w.policy.Tools.Allow, tl.Name())
	}
	return w
}

// create does what the service api does.
func (w *world) create() string {
	w.t.Helper()
	id, disk := log.NewRunID(), &crashtest.Disk{}
	if _, err := loop.Start(w.t.Context(), loop.Config{Store: disk.Open(0, false), Keeper: w.table, Door: fake.New(), Tools: w.tools, MaxTokens: 1, Program: "test"},
		loop.Create{Run: id, Model: "small", Door: "anthropic_messages", Task: "Go.", Person: true}); err != nil {
		w.t.Fatal(err)
	}
	w.disks[id] = disk
	w.table.mu.Lock()
	w.table.rows[id] = &row{Outcome: runs.Outcome{State: runs.Queued}}
	w.table.mu.Unlock()
	return id
}

type store struct {
	log.Store
	w *world
}

func (s store) Append(ctx context.Context, seq uint64, e log.Entry) (log.Entry, error) {
	if s.w.isAway() {
		return log.Entry{}, errAway
	}
	return s.Store.Append(ctx, seq, e)
}

func (w *world) isAway() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.away }

func (w *world) setAway(away bool) { w.mu.Lock(); w.away = away; w.mu.Unlock() }

// copy starts a worker and gives the way to stop it.
func (w *world) copy(most int, model door.Door) (stop func()) {
	ctx, cancel := context.WithCancel(w.t.Context())
	worker := &Worker{Program: "test", Seal: func(context.Context, string, string) (func([]byte) []byte, error) {
		return func(b []byte) []byte { return append([]byte("sealed"), b...) }, nil
	}, Table: w.table, Cache: w.leases, Queue: w.wakes, Max: func() int { return most },
		Open: func(_ context.Context, id, _ string) (log.Store, error) {
			if w.isAway() {
				return nil, errAway
			}
			return store{w.disks[id].Open(0, false), w}, nil
		},
		EndCredential: func(_ context.Context, id string) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.gone = append(w.gone, id)
			return w.noEnd
		},
		Equip: func(context.Context, runs.Taken, *log.Start, log.Store, *trace.Run) (loop.Config, error) {
			return loop.Config{Door: model, Tools: w.tools, MaxTokens: 100, Policy: w.policy}, nil
		}}
	w.copies.Go(func() { worker.Run(ctx) })
	return cancel
}

func (w *world) kinds(id string, kind log.Kind) (n int) {
	entries, err := w.disks[id].Open(0, false).Read(w.t.Context(), 1)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, e := range entries {
		if e.Body.Kind() == kind {
			n++
		}
	}
	return n
}

func (w *world) is(id, state, cause string) {
	w.t.Helper()
	synctest.Wait()
	if r := w.table.row(id); r.State != state || r.Cause != cause {
		w.t.Fatalf("the run is %s %s, not %s %s", r.State, r.Cause, state, cause)
	}
}

// says and calls are answers of the model.
func says() fake.Step {
	return fake.Step{Answer: &door.Answer{Stop: log.StopDone, Blocks: []log.Block{{Type: log.BlockText, Text: "Done."}}}}
}

func calls(names ...string) fake.Step {
	a := &door.Answer{Stop: log.StopTools}
	for i, name := range names {
		a.Blocks = append(a.Blocks, log.Block{Type: log.BlockToolCall, Call: "c" + string(rune('1'+i)), Tool: name, Args: `{}`})
	}
	return fake.Step{Answer: a}
}

// script answers by what the conversation holds, so that it fits whichever copy asks.
func script(steps ...fake.Step) *fake.Model {
	return fake.NewFunc(func(req *door.Request) fake.Step {
		n := 0
		for _, m := range req.Messages {
			if m.Role == door.RoleAssistant {
				n++
			}
		}
		return steps[min(n, len(steps)-1)]
	})
}

// inTime runs a test with a clock of its own, in which the copies stop at the end.
func inTime(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, f)
}

func TestRun_IsTakenByOneOfTwo(t *testing.T) {
	for _, woken := range []bool{true, false} {
		inTime(t, func(t *testing.T) {
			var bench testtools.Bench
			send := bench.New("send", log.EffectOnce, nil)
			w := newWorld(t, send)
			one, two := w.copy(10, script(calls("send"), says())), w.copy(10, script(calls("send"), says()))
			synctest.Wait()
			id := w.create()
			if woken {
				w.wakes.wake(id)
			} else {
				time.Sleep(lookEvery)
			}
			w.is(id, runs.Ended, loop.CauseDone)
			if r := w.table.row(id); send.Runs() != 1 || w.table.settled != 1 || r.Turns != 2 || r.ModelCalls != 2 || r.ToolUses != 1 {
				t.Errorf("%d runs, settled %d times, %+v", send.Runs(), w.table.settled, r)
			}
			one()
			two()
			w.copies.Wait()
		})
	}
}

func TestTwoHolders_OneStops(t *testing.T) {
	inTime(t, func(t *testing.T) {
		var bench testtools.Bench
		slow := bench.New("send", log.EffectOnce, func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
			time.Sleep(25 * time.Second)
			return tool.Result{Text: "sent"}, nil
		})
		w := newWorld(t, slow)
		w.leases.blind = true
		id := w.create()
		one := w.copy(10, script(calls("send"), says()))
		time.Sleep(time.Second)
		two := w.copy(10, script(calls("send"), says()))
		time.Sleep(2 * time.Minute)
		w.is(id, runs.Ended, loop.CauseDone)
		if slow.Runs() != 1 {
			t.Errorf("the tool ran %d times", slow.Runs())
		}
		one()
		two()
		w.copies.Wait()
	})
}

func TestRun_GoesOnInAnotherCopy(t *testing.T) {
	inTime(t, func(t *testing.T) {
		var bench testtools.Bench
		began := 0
		read := bench.New("look", log.EffectRead, func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
			if began++; began == 1 {
				<-ctx.Done()
				return tool.Result{}, ctx.Err()
			}
			return tool.Result{Text: "seen"}, nil
		})
		w := newWorld(t, read)
		id := w.create()
		one := w.copy(10, script(calls("look"), says()))
		w.is(id, runs.Running, "")
		one()
		w.copies.Wait()
		w.is(id, runs.Queued, "")
		two := w.copy(10, script(calls("look"), says()))
		time.Sleep(time.Second)
		w.is(id, runs.Ended, loop.CauseDone)
		two()
		w.copies.Wait()
	})
}

func TestQuestion_HoldsNoWorker(t *testing.T) {
	inTime(t, func(t *testing.T) {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		w := newWorld(t, send)
		w.policy.Tools.Allow = nil
		first := w.create()
		stop := w.copy(1, script(calls("send"), says()))
		w.is(first, runs.Waiting, "")
		second := w.create() // there is room for it
		time.Sleep(lookEvery)
		w.is(second, runs.Waiting, "")
		asks := w.kinds(first, log.KindAsk)
		if due := w.table.row(first).Due; !due.After(time.Now()) {
			t.Fatalf("the question ends %v", due)
		}
		time.Sleep(time.Until(w.table.row(second).Due) + 2*lookEvery)
		w.is(first, runs.Ended, loop.CauseDone)
		if send.Runs() != 0 || asks != 1 || w.kinds(first, log.KindAsk) != 1 || w.kinds(first, log.KindAnswer) != 1 {
			t.Errorf("%d runs, %d questions", send.Runs(), asks)
		}
		stop()
		w.copies.Wait()
	})
}

// slowly is a run that is at work for so long.
func slowly(d time.Duration) *testtools.Tool {
	var bench testtools.Bench
	return bench.New("look", log.EffectRead, func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
		select {
		case <-ctx.Done():
			return tool.Result{}, ctx.Err()
		case <-time.After(d):
			return tool.Result{Text: "seen"}, nil
		}
	})
}

func TestObjectStoreAway(t *testing.T) {
	for _, away := range []time.Duration{2 * time.Minute, tryFor + 40*time.Second} {
		inTime(t, func(t *testing.T) {
			w := newWorld(t, slowly(10*time.Second))
			id := w.create()
			stop := w.copy(1, script(calls("look"), says()))
			time.Sleep(time.Second)
			w.setAway(true)
			time.Sleep(away)
			want := runs.Running
			if away > tryFor {
				want = runs.Queued
			}
			w.is(id, want, "")
			w.setAway(false)
			time.Sleep(restFor + 2*lookEvery)
			w.is(id, runs.Ended, loop.CauseDone)
			stop()
			w.copies.Wait()
		})
	}
}

func TestCacheAway(t *testing.T) {
	inTime(t, func(t *testing.T) {
		w := newWorld(t, slowly(3*time.Minute))
		id := w.create()
		stop := w.copy(10, script(calls("look"), says()))
		time.Sleep(time.Second)
		w.leases.change(func() { w.leases.away = true })
		late := w.create()
		time.Sleep(time.Minute)
		w.is(late, runs.Queued, "") // nobody can take it
		w.leases.change(func() { w.leases.away = false; clear(w.leases.held) })
		time.Sleep(2*time.Minute + 2*lookEvery)
		w.is(id, runs.Ended, loop.CauseDone)
		if n := w.kinds(id, log.KindResume); n != 1 {
			t.Errorf("the run was taken up %d times", n)
		}
		time.Sleep(3 * time.Minute)
		w.is(late, runs.Ended, loop.CauseDone)
		stop()
		w.copies.Wait()
	})
}

func TestLeaseTakenByAnother(t *testing.T) {
	inTime(t, func(t *testing.T) {
		w := newWorld(t, slowly(time.Hour/4))
		id := w.create()
		stop := w.copy(10, script(calls("look"), says()))
		time.Sleep(time.Second)
		w.leases.change(func() { w.leases.held[leaseOf(id)], w.leases.ends[leaseOf(id)] = "another", time.Now().Add(time.Hour) })
		time.Sleep(2 * renewEvery)
		w.is(id, runs.Running, "") // the other one writes how it goes on
		if w.table.settled != 0 || w.leases.held[leaseOf(id)] != "another" {
			t.Error("the first one still writes")
		}
		stop()
		w.copies.Wait()
	})
}

func TestDatabaseAway(t *testing.T) {
	inTime(t, func(t *testing.T) {
		var bench testtools.Bench
		send, look := bench.New("send", log.EffectOnce, nil), slowly(10*time.Second)
		w := newWorld(t, look, send)
		id := w.create()
		stop := w.copy(10, script(calls("look"), calls("look", "send"), says()))
		time.Sleep(time.Second)
		w.table.set(true)
		time.Sleep(time.Minute)
		var ends []string
		entries, err := w.disks[id].Open(0, false).Read(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if end, ok := e.Body.(*log.ToolEnd); ok {
				ends = append(ends, string(end.Outcome))
			}
		}
		if send.Runs() != 0 || look.Runs() != 2 || !slices.Equal(ends, []string{"ok", "ok", "error"}) {
			t.Errorf("the calls ended %v, sent %d times", ends, send.Runs())
		}
		w.table.set(false)
		time.Sleep(lookEvery)
		w.is(id, runs.Ended, loop.CauseDone)
		stop()
		w.copies.Wait()
	})
}

func TestMostRunsOfACopy(t *testing.T) {
	inTime(t, func(t *testing.T) {
		w := newWorld(t, slowly(time.Minute))
		var all []string
		for range 3 {
			all = append(all, w.create())
		}
		stop := w.copy(2, script(calls("look"), says()))
		synctest.Wait()
		running := 0
		for _, id := range all {
			if w.table.row(id).State == runs.Running {
				running++
			}
		}
		if running != 2 {
			t.Errorf("%d runs at once", running)
		}
		time.Sleep(3 * time.Minute)
		for _, id := range all {
			w.is(id, runs.Ended, loop.CauseDone)
		}
		stop()
		w.copies.Wait()
	})
}

// send does what the service api does with something that a person sends.
func (w *world) send(id string, body log.Body) {
	w.t.Helper()
	data, err := log.MarshalItem(body)
	if err == nil {
		err = w.disks[id].Open(0, false).PutItem(w.t.Context(), log.NewItemID(), data)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	w.table.mu.Lock()
	defer w.table.mu.Unlock()
	r := w.table.rows[id]
	r.told++
	if r.State == runs.Ended || r.State == runs.Waiting {
		r.Outcome = runs.Outcome{State: runs.Queued}
	}
}

func TestStop_CutsACallWithoutAMessage(t *testing.T) {
	inTime(t, func(t *testing.T) {
		w := newWorld(t, slowly(20*time.Minute))
		id := w.create()
		stop := w.copy(1, script(calls("look"), says()))
		w.is(id, runs.Running, "")
		w.send(id, &log.Signal{Signal: log.SignalStop})
		time.Sleep(inboxEvery + time.Millisecond)
		w.is(id, runs.Ended, loop.CausePerson)
		w.send(id, &log.User{Text: "Go on."})
		time.Sleep(lookEvery)
		w.is(id, runs.Ended, loop.CauseDone)
		if n := w.kinds(id, log.KindToolEnd); n != 1 {
			t.Errorf("%d calls are closed", n)
		}
		stop()
		w.copies.Wait()
	})
}

// What a person sends while the worker is about to leave the run is not left lying.
func TestMessageInTheLastMoment(t *testing.T) {
	inTime(t, func(t *testing.T) {
		w := newWorld(t)
		id, sent := w.create(), false
		w.table.before = func() {
			if !sent {
				sent = true
				w.send(id, &log.User{Text: "One more thing."})
			}
		}
		stop := w.copy(1, script(says()))
		w.is(id, runs.Ended, loop.CauseDone)
		if n := w.kinds(id, log.KindUser); n != 2 || w.table.settled != 1 {
			t.Errorf("%d messages were read, and the run was left %d times", n, w.table.settled)
		}
		stop()
		w.copies.Wait()
	})
}

func TestWhatFollowersHear(t *testing.T) {
	inTime(t, func(t *testing.T) {
		var bench testtools.Bench
		w := newWorld(t, bench.New("look", log.EffectRead, nil))
		id := w.create()
		stop := w.copy(1, script(calls("look"), says()))
		w.is(id, runs.Ended, loop.CauseDone)
		entries, err := w.disks[id].Open(0, false).Read(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		next, parts, holder := 2, 0, w.wakes.told[0].Holder // the first entry was there before the worker
		for _, n := range w.wakes.told {
			if n.Holder != holder {
				t.Error("another holder")
			}
			if n.Delta == nil {
				if n.Seq != uint64(next) {
					t.Errorf("entry %d is told, not %d", n.Seq, next)
				}
				next++
				continue
			}
			var d live.Delta
			plain, sealed := bytes.CutPrefix(n.Delta, []byte("sealed"))
			if err := json.Unmarshal(plain, &d); err != nil || !sealed {
				t.Fatal(err, sealed)
			}
			// It comes after the start of its call and before the answer.
			if parts++; d != (live.Delta{Answer: uint64(next - 1), Text: "Done."}) || entries[next-1].Body.Kind() != log.KindAssistant {
				t.Errorf("%+v before entry %d", d, next)
			}
		}
		if next != len(entries)+1 || parts != 1 {
			t.Errorf("%d of %d entries and %d parts were told", next-1, len(entries), parts)
		}
		stop()
		w.copies.Wait()
	})
}

// Text that comes slowly goes out in parts, each with its number.
func TestTextInParts(t *testing.T) {
	inTime(t, func(t *testing.T) {
		var got []live.Delta
		r := &telling{Store: (&crashtest.Disk{}).Open(0, false), seal: func(b []byte) []byte { return b }, answer: 7, publish: func(n live.News) {
			var d live.Delta
			if err := json.Unmarshal(n.Delta, &d); err != nil {
				t.Error(err)
			}
			got = append(got, d)
		}}
		for _, e := range []door.Event{{Type: door.BlockText, Text: "a"}, {Type: door.BlockThinking, Text: "secret"}, {Type: door.BlockText, Text: "b"},
			{Type: door.BlockToolCall, Tool: "look"}, {Type: door.BlockText, Text: "c"}} {
			r.hear(e)
			time.Sleep(gatherFor * 2 / 3)
		}
		time.Sleep(gatherFor)
		synctest.Wait()
		if want := []live.Delta{{Answer: 7, Part: 0, Text: "a"}, {Answer: 7, Part: 1, Text: "b"}, {Answer: 7, Part: 2, Text: "c"}}; !slices.Equal(got, want) {
			t.Errorf("%+v", got)
		}
	})
}

func TestEventsOfARun(t *testing.T) {
	const asked, answered, done = "odin.sleipnir.question.opened call", "odin.sleipnir.question.closed timeout", "odin.sleipnir.run.ended done"
	waits := func(w *world, id string) {
		w.is(id, runs.Waiting, "")
		time.Sleep(time.Until(w.table.row(id).Due) + 2*lookEvery)
		w.is(id, runs.Ended, loop.CauseDone)
	}
	for name, one := range map[string]struct {
		do   func(w *world, id string)
		want string
	}{
		"all is well": {waits, strings.Join([]string{asked, answered, done}, ", ")},
		"the queue is away to the end": {func(w *world, id string) {
			w.wakes.setAway(true)
			waits(w, id)
			if got := w.wakes.events(); got != "" {
				w.t.Error(got)
			}
			w.wakes.setAway(false)
		}, strings.Join([]string{asked, answered, done}, ", ")},
	} {
		t.Run(name, func(t *testing.T) {
			inTime(t, func(t *testing.T) {
				var bench testtools.Bench
				w := newWorld(t, bench.New("send", log.EffectOnce, nil))
				w.policy.Tools.Allow = nil
				id := w.create()
				stop := w.copy(1, script(calls("send"), says()))
				one.do(w, id)
				time.Sleep(2 * lookEvery)
				w.wakes.mu.Lock()
				events := slices.Collect(maps.Values(w.wakes.kept))
				w.wakes.mu.Unlock()
				slices.SortFunc(events, func(a, b string) int { return strings.Index(one.want, a) - strings.Index(one.want, b) })
				if got := strings.Join(events, ", "); got != one.want {
					t.Error(got)
				}
				w.table.mu.Lock()
				if r := w.table.rows[id]; r.untold != "" || r.seq == 0 {
					t.Errorf("%+v", r)
				}
				w.table.mu.Unlock()
				stop()
				w.copies.Wait()
			})
		})
	}
}

// The worker dies right after the last entry, before it can write or send anything.
func TestEventOfAnEnd_AfterACrash(t *testing.T) {
	inTime(t, func(t *testing.T) {
		w := newWorld(t)
		id := w.create()
		stop := w.copy(1, script(says()))
		w.is(id, runs.Ended, loop.CauseDone)
		stop()
		w.copies.Wait()

		w.table.mu.Lock()
		*w.table.rows[id] = row{Outcome: runs.Outcome{State: runs.Running}, holder: "hld_dead"}
		w.table.mu.Unlock()
		w.wakes.mu.Lock()
		w.wakes.kept = nil
		w.wakes.mu.Unlock()
		stop = w.copy(1, script())
		w.is(id, runs.Ended, loop.CauseDone)
		time.Sleep(time.Second)
		if got := w.wakes.events(); got != "odin.sleipnir.run.ended done" {
			t.Error(got)
		}
		stop()
		w.copies.Wait()
	})
}

// A run that can call nothing any more waits, and holds no worker. It goes on when its user has sent something.
func TestCredential_EndedRunWaits(t *testing.T) {
	inTime(t, func(t *testing.T) {
		w := newWorld(t)
		id := w.create()
		var calls int
		stop := w.copy(10, doorFunc(func() (*door.Answer, error) {
			if calls++; calls == 1 {
				return nil, cred.ErrNone
			}
			return &door.Answer{Raw: []byte("{}"), Stop: log.StopDone, Blocks: []log.Block{{Type: log.BlockText, Text: "Done."}}}, nil
		}))
		defer stop()
		time.Sleep(time.Hour)
		w.is(id, runs.Waiting, runs.CauseCredential)
		if calls != 1 {
			t.Fatalf("the model was asked %d times", calls)
		}
		w.table.mu.Lock()
		w.table.rows[id].State, w.table.rows[id].Due = runs.Queued, time.Time{} // as Tell does
		w.table.mu.Unlock()
		w.wakes.wake(id)
		w.is(id, runs.Ended, loop.CauseDone)
	})
}

// The credential of a run that has ended is ended once, and tried again while Heimdall is away.
func TestCredential_EndedWithTheRun(t *testing.T) {
	inTime(t, func(t *testing.T) {
		w := newWorld(t)
		id := w.create()
		w.table.rows[id].credential, w.noEnd = true, cred.ErrAway
		stop := w.copy(10, script(says()))
		defer stop()
		time.Sleep(lookEvery * 5 / 2)
		w.is(id, runs.Ended, loop.CauseDone)
		w.mu.Lock()
		tried := len(w.gone)
		w.noEnd = nil
		w.mu.Unlock()
		time.Sleep(10 * lookEvery)
		synctest.Wait()
		if tried < 2 || len(w.gone) != tried+1 || w.gone[0] != id {
			t.Errorf("ended %v after %d tries", w.gone, tried)
		}
	})
}

type doorFunc func() (*door.Answer, error)

func (f doorFunc) Call(context.Context, *door.Request, door.Options, func(door.Event)) (*door.Answer, error) {
	return f()
}
