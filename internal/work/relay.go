package work

import (
	"context"

	"github.com/iRavenIO/sleipnir/internal/live"
	"github.com/iRavenIO/sleipnir/log"
)

// telling is a log that says when it has grown.
type telling struct {
	log.Store
	tell func(seq uint64)
}

func (t *telling) Append(ctx context.Context, seq uint64, e log.Entry) (log.Entry, error) {
	kept, err := t.Store.Append(ctx, seq, e)
	if err == nil {
		t.tell(kept.Seq)
	}
	return kept, err
}

// relay makes a run tell its followers. Nobody waits for them: the message goes out when the queue takes it.
func (w *Worker) relay(ctx context.Context, id string, h *hold, store log.Store) log.Store {
	return &telling{store, func(seq uint64) {
		_ = w.Queue.PublishPlain(context.WithoutCancel(ctx), live.Subject(id), live.News{Holder: h.name, Seq: seq})
	}}
}
