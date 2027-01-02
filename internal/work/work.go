// Package work holds runs and takes their turns. A copy takes a run by a lease in the cache, gives it back when it stops,
// and keeps nothing that another copy needs.
//
// The lease only saves work. When two copies believe that they hold one run, the log decides: the first entry of the
// second one is refused, and it stops.
package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"

	"github.com/iRavenIO/sleipnir/internal/cred"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/internal/trace"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
)

const (
	leaseLife  = 30 * time.Second
	renewEvery = 10 * time.Second
	lookEvery  = 10 * time.Second
	// inboxEvery is how often a holder looks for what a person has sent, should no message name the run.
	inboxEvery = 2 * time.Second
	// tryFor is how long a holder tries again when a store is away, before it gives the run up.
	tryFor = 5 * time.Minute
	// restFor is how long a run rests after it was given up.
	restFor = time.Minute
	// leaveIn is how long a copy that stops has to write that its runs are free.
	leaveIn = 5 * time.Second
	// page is how many runs are read at once.
	page = 500
)

// Table is where the runs stand. *runs.Table is one.
type Table interface {
	log.HeadKeeper
	Due(ctx context.Context, limit int) ([]string, error)
	Begun(ctx context.Context, after string, limit int) ([]string, error)
	Take(ctx context.Context, id, holder string) (runs.Taken, bool, error)
	Settle(ctx context.Context, id, holder string, told int64, o runs.Outcome) (more int64, err error)
	Untold(ctx context.Context, limit int) ([]runs.Untold, error)
	Told(ctx context.Context, id, holder string, seq uint64) error
	Over(ctx context.Context, limit int) ([]runs.Over, error)
	DropCredential(ctx context.Context, o runs.Over) error
}

// Queue hears of runs and tells of them. *queue.Conn is one.
type Queue interface {
	Follow(ctx context.Context, subject string, h func(queue.Message)) error
	PublishPlain(ctx context.Context, subject string, data any) error
	PublishAs(ctx context.Context, subject, id string, actor queue.Actor, data any) error
}

// Worker holds runs.
type Worker struct {
	Table Table
	// Open opens the log of a run with its sealed data key.
	Open func(ctx context.Context, id, sealedKey string) (log.Store, error)
	// Seal gives the way to seal the text that a run tells before it is in the log. Without it a run tells no text.
	Seal  func(ctx context.Context, id, sealedKey string) (func([]byte) []byte, error)
	Cache cache.Client
	Queue Queue
	// Wake is the subject of the messages that name a run.
	Wake string
	// Max is the most runs that this copy holds.
	Max func() int
	// Equip gives the door, the tools and the policy of a run from the first entry of its log. The worker fills in the
	// rest.
	Equip func(ctx context.Context, got runs.Taken, start *log.Start, store log.Store, spans *trace.Run) (loop.Config, error)
	// Trace sends the spans of a run until ctx ends. Without it they go nowhere.
	Trace func(ctx context.Context, run string, got runs.Taken, spans *trace.Run)
	// EndCredential ends what a run shows at the other products of Odin.
	EndCredential func(ctx context.Context, run string) error
	// Program is the version that a log names.
	Program string

	mu    sync.Mutex
	holds map[string]*hold
	work  sync.WaitGroup
}

// hold is a run that this copy has.
type hold struct {
	mu   sync.Mutex
	run  *loop.Run // nil until the log is open
	name string    // of this holder, in the lease and in the table
}

func (h *hold) set(r *loop.Run) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.run = r
}

func (h *hold) look() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.run != nil {
		h.run.Look()
	}
}

// Run takes runs until ctx ends. It comes back when each run that it held is given back.
func (w *Worker) Run(ctx context.Context) {
	defer w.work.Wait()
	named := make(chan string, page)
	for w.Queue.Follow(ctx, w.Wake, func(m queue.Message) {
		var body struct {
			Run string `json:"run"`
		}
		if json.Unmarshal(m.Data, &body) != nil || log.CheckRunID(body.Run) != nil {
			return
		}
		select {
		case named <- body.Run:
		default: // the next look finds it
		}
	}) != nil {
		if !pause(ctx, lookEvery) {
			return
		}
		w.look(ctx)
	}
	tick := time.NewTicker(lookEvery)
	defer tick.Stop()
	w.work.Go(func() {
		for w.lookUntold(ctx); pause(ctx, lookEvery); {
			w.lookUntold(ctx)
		}
	})
	w.work.Go(func() {
		for w.endCredentials(ctx); pause(ctx, lookEvery); {
			w.endCredentials(ctx)
		}
	})
	w.look(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-named:
			w.take(ctx, id)
		case <-tick.C:
			w.look(ctx)
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// look takes the runs that wait, and then those whose worker is gone.
func (w *Worker) look(ctx context.Context) {
	due, err := w.Table.Due(ctx, page)
	for _, id := range due {
		if !w.take(ctx, id) {
			return
		}
	}
	for after := ""; err == nil; {
		var begun []string
		if begun, err = w.Table.Begun(ctx, after, page); len(begun) == 0 {
			break
		}
		for _, id := range begun {
			if !w.has(id) && !w.take(ctx, id) {
				return
			}
		}
		after = begun[len(begun)-1]
	}
	if err != nil && ctx.Err() == nil {
		logx.Event(ctx, "work.not_looked", logx.ErrorKind("database"))
	}
}

func (w *Worker) has(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.holds[id] != nil
}

func leaseOf(id string) string { return cache.Key("sleipnir", "lease", id) }

// take holds a run if nobody else does. It says whether it makes sense to take another one.
func (w *Worker) take(ctx context.Context, id string) bool {
	h := &hold{name: ids.New("hld")}
	w.mu.Lock()
	if w.holds == nil {
		w.holds = map[string]*hold{}
	}
	if mine := w.holds[id]; mine != nil {
		w.mu.Unlock()
		mine.look()
		return true
	}
	if ctx.Err() != nil || len(w.holds) >= w.Max() {
		w.mu.Unlock()
		return false
	}
	w.holds[id] = h
	w.mu.Unlock()
	drop := func() {
		w.mu.Lock()
		delete(w.holds, id)
		w.mu.Unlock()
	}

	free, err := w.Cache.SetNX(ctx, leaseOf(id), h.name, leaseLife)
	if err != nil || !free {
		drop()
		return err == nil // without the cache nobody can take anything
	}
	got, ok, err := w.Table.Take(ctx, id, h.name)
	if err != nil && ctx.Err() == nil {
		logx.Event(ctx, "run.not_taken", logx.ID(id), logx.ErrorKind("database"))
	}
	if err != nil || !ok {
		w.release(ctx, id, h)
		drop()
		return err == nil
	}
	w.work.Go(func() {
		defer drop()
		defer w.release(ctx, id, h)
		w.hold(ctx, id, h, got)
	})
	return true
}

// release gives the lease back, unless somebody else has it by now.
func (w *Worker) release(ctx context.Context, id string, h *hold) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaveIn)
	defer cancel()
	_, _ = cache.DelIf(ctx, w.Cache, leaseOf(id), h.name) // otherwise it ends by itself
}

var errLost = errors.New("another worker has the lease")

// renew keeps the lease until ctx ends. Without the cache the run goes on.
func (w *Worker) renew(ctx context.Context, id string, h *hold, lost context.CancelCauseFunc) {
	for pause(ctx, renewEvery) {
		kept, err := cache.SetIf(ctx, w.Cache, leaseOf(id), h.name, h.name, leaseLife)
		if err != nil || kept {
			continue
		}
		// It ran out while the cache or this process was away. Nobody may have noticed.
		if again, err := w.Cache.SetNX(ctx, leaseOf(id), h.name, leaseLife); err == nil && !again {
			lost(errLost)
			return
		}
	}
}

// hold goes on with a run until it ends, waits or belongs to somebody else, or until ctx ends.
func (w *Worker) hold(ctx context.Context, id string, h *hold, got runs.Taken) {
	held, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	w.work.Go(func() { w.renew(held, id, h, stop) })
	w.work.Go(func() {
		for pause(held, inboxEvery) {
			h.look()
		}
	})

	events := newOutbox(id, got.Kind, got.User, got.Seq)
	w.work.Go(func() { w.keepSending(held, events) })
	spans := trace.New(id)
	if w.Trace != nil {
		taken := got // the loop below changes got
		w.work.Go(func() { w.Trace(held, id, taken, spans) })
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaveIn)
		defer cancel()
		_ = w.finish(ctx, id, h.name, events) // the next look does it
	}()

	var failing time.Time
	for {
		began := time.Now()
		out, err := w.goOn(held, id, h, got, events, spans)
		if err == nil {
			if got.Told = w.settle(held, id, h, got.Told, out); got.Told == 0 {
				return
			}
			continue // a person has sent something in the last moment
		}
		if errors.Is(context.Cause(held), errLost) || errors.Is(err, log.ErrConflict) {
			logx.Event(ctx, "run.held_by_another", logx.ID(id))
			return
		}
		if ctx.Err() != nil {
			w.settle(held, id, h, got.Told, runs.Outcome{State: runs.Queued})
			return
		}
		// What ran for a while before it failed is a new failure.
		if failing.IsZero() || time.Since(began) > restFor {
			failing = time.Now()
		}
		if time.Since(failing) >= tryFor {
			logx.Event(ctx, "run.given_up", logx.ID(id))
			w.settle(held, id, h, got.Told, runs.Outcome{State: runs.Queued, Due: time.Now().Add(restFor)})
			return
		}
		logx.Event(ctx, "run.broke_off", logx.ID(id), logx.ErrorKind("store"))
		pause(held, 5*time.Second)
	}
}

// settle writes how the run is left, and tries until it stands. When the worker stops, it tries for a moment only: whoever
// takes the run next finds the same in the log. It gives a number if the run is not left: see runs.Table.Settle.
func (w *Worker) settle(held context.Context, id string, h *hold, told int64, o runs.Outcome) (more int64) {
	for held.Err() == nil {
		more, err := w.Table.Settle(held, id, h.name, told, o)
		if err == nil {
			return more
		}
		logx.Event(held, "run.state_not_written", logx.ID(id), logx.ErrorKind("database"))
		pause(held, 5*time.Second)
	}
	if errors.Is(context.Cause(held), errLost) {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(held), leaveIn)
	defer cancel()
	if more, _ = w.Table.Settle(ctx, id, h.name, told, o); more > 0 {
		_, _ = w.Table.Settle(ctx, id, h.name, more, runs.Outcome{State: runs.Queued})
	}
	return 0
}

// goOn takes the run up from its log and gives how it is left. An error says that it has not come to an end and does not
// wait for a person.
func (w *Worker) goOn(ctx context.Context, id string, h *hold, got runs.Taken, events *outbox, spans *trace.Run) (runs.Outcome, error) {
	var out runs.Outcome
	store, err := w.Open(ctx, id, got.Key)
	if err != nil {
		return out, err
	}
	entries, err := store.Read(ctx, 1)
	if err != nil {
		return out, err
	}
	if len(entries) == 0 {
		return out, loop.ErrNoRun
	}
	events.see(entries...)
	spans.Replay(entries)
	start, ok := entries[0].Body.(*log.Start)
	if !ok {
		return out, fmt.Errorf("%w: it does not begin with start", loop.ErrLog)
	}
	cfg, err := w.Equip(ctx, got, start, store, spans)
	if err != nil {
		return out, err
	}
	var seal func([]byte) []byte
	if w.Seal != nil {
		if seal, err = w.Seal(ctx, id, got.Key); err != nil {
			return out, err
		}
	}
	told := w.relay(ctx, id, h, store, seal, events, spans)
	cfg.Emit = told.hear
	cfg.Store, cfg.Keeper, cfg.Program, cfg.LeaveAtAsk = told, w.Table, w.Program, true
	// The text can hold anything.
	cfg.Report = func(string) { logx.Event(ctx, "run.reported", logx.ID(id)) }
	r, err := loop.Resume(ctx, cfg, loop.ResumeOptions{RestoredBefore: got.RestoredBefore})
	if err != nil {
		return out, err
	}
	h.set(r)
	defer h.set(nil)
	end, err := r.Go(ctx)
	out = count(r.Entries())
	var waits *loop.Waits
	switch {
	case errors.As(err, &waits):
		spans.Rest()
		out.State, out.Due = runs.Waiting, waits.Until
		return out, nil
	case errors.Is(err, cred.ErrNone):
		spans.Rest()
		return noCredential(out, got.Kind), nil
	case err != nil:
		return out, err
	}
	out.State, out.Cause = runs.Ended, end.Cause
	out.Handed, out.Value, out.Tries = end.Outcome, end.Value, end.Tries
	return out, nil
}

func count(entries []log.Entry) (o runs.Outcome) {
	for _, e := range entries {
		switch e.Body.(type) {
		case *log.Assistant:
			o.Turns++
		case *log.ModelStart:
			o.ModelCalls++
		case *log.ToolStart:
			o.ToolUses++
		}
	}
	return o
}
