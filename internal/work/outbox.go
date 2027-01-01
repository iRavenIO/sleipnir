package work

import (
	"context"
	"sync"
	"time"

	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"

	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/internal/tell"
	"github.com/iRavenIO/sleipnir/log"
)

// outbox holds the events of a run that the queue has not taken.
type outbox struct {
	mu     sync.Mutex
	teller tell.Teller
	seen   uint64 // the last entry
	sent   uint64 // the last entry whose events the queue has
	events []*tell.Event
	more   chan struct{}
}

func newOutbox(run, kind, owner string, sent uint64) *outbox {
	return &outbox{teller: tell.Teller{Run: run, Kind: kind, User: owner}, sent: sent, more: make(chan struct{}, 1)}
}

// see takes entries of the log in their order. It knows those that it has seen.
func (o *outbox) see(entries ...log.Entry) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, e := range entries {
		if e.Seq <= o.seen {
			continue
		}
		o.seen = e.Seq
		if event := o.teller.See(e); event != nil && event.Seq > o.sent {
			o.events = append(o.events, event)
			select {
			case o.more <- struct{}{}:
			default:
			}
		}
	}
}

// send gives the events to the queue, and says how far the log is told.
func (o *outbox) send(ctx context.Context, q Queue) (upTo uint64, err error) {
	for {
		o.mu.Lock()
		if len(o.events) == 0 {
			defer o.mu.Unlock()
			return o.seen, nil
		}
		next := o.events[0]
		o.mu.Unlock()
		if err := q.PublishAs(ctx, next.Subject, next.ID, queue.Actor{}, next.Data); err != nil {
			return 0, err
		}
		o.mu.Lock()
		if len(o.events) > 0 && o.events[0] == next {
			o.events, o.sent = o.events[1:], next.Seq
		}
		o.mu.Unlock()
	}
}

// keepSending sends each event soon after its entry, until ctx ends.
func (w *Worker) keepSending(ctx context.Context, o *outbox) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-o.more:
		}
		for {
			if _, err := o.send(ctx, w.Queue); err == nil || !pause(ctx, 5*time.Second) {
				break
			}
		}
	}
}

// finish sends what is left when the holder has left the run. If the queue is away, the next look does it.
func (w *Worker) finish(ctx context.Context, id, holder string, o *outbox) error {
	upTo, err := o.send(ctx, w.Queue)
	if err == nil {
		err = w.Table.Told(ctx, id, holder, upTo)
	}
	if err != nil && ctx.Err() == nil {
		logx.Event(ctx, "run.events_wait", logx.ID(id))
	}
	return err
}

// lookUntold sends the events of runs whose holder could not.
func (w *Worker) lookUntold(ctx context.Context) {
	left, err := w.Table.Untold(ctx, page)
	for _, u := range left {
		if ctx.Err() != nil {
			return
		}
		o := newOutbox(u.ID, u.Kind, u.User, u.Seq)
		if err := w.replay(ctx, u, o); err != nil {
			logx.Event(ctx, "run.events_wait", logx.ID(u.ID), logx.ErrorKind("store"))
			continue // the next one may be readable
		}
		if w.finish(ctx, u.ID, u.Holder, o) != nil {
			return // the queue is away for all of them
		}
	}
	if err != nil && ctx.Err() == nil {
		logx.Event(ctx, "work.not_looked", logx.ErrorKind("database"))
	}
}

func (w *Worker) replay(ctx context.Context, u runs.Untold, o *outbox) error {
	store, err := w.Open(ctx, u.ID, u.Key)
	if err != nil {
		return err
	}
	entries, err := store.Read(ctx, 1)
	o.see(entries...)
	return err
}
