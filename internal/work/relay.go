package work

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/internal/live"
	"github.com/iRavenIO/sleipnir/internal/trace"
	"github.com/iRavenIO/sleipnir/log"
)

// gatherFor is how long the text of an answer is gathered before it goes out.
const gatherFor = 100 * time.Millisecond

// telling is a log that says when it has grown, and sends the text that the model writes before it is in the log.
// Nobody waits for those who follow: a message goes out when the queue takes it.
type telling struct {
	log.Store
	publish func(live.News)
	seal    func([]byte) []byte
	events  *outbox
	spans   *trace.Run

	mu     sync.Mutex
	text   strings.Builder
	answer uint64 // the entry with which the call in flight began
	part   int
	timer  *time.Timer
}

// relay makes a run tell its followers. Without seal it tells them no text.
func (w *Worker) relay(ctx context.Context, id string, h *hold, store log.Store, seal func([]byte) []byte, events *outbox, spans *trace.Run) *telling {
	return &telling{Store: store, seal: seal, events: events, spans: spans, publish: func(n live.News) {
		n.Holder = h.name
		_ = w.Queue.PublishPlain(context.WithoutCancel(ctx), live.Subject(id), n)
	}}
}

func (t *telling) Append(ctx context.Context, seq uint64, e log.Entry) (log.Entry, error) {
	kept, err := t.Store.Append(ctx, seq, e)
	if err != nil {
		return kept, err
	}
	t.events.see(kept)
	t.spans.See(kept)
	t.mu.Lock()
	defer t.mu.Unlock()
	switch e.Body.(type) {
	case *log.ModelStart:
		t.text.Reset() // what is left of a call that failed
		t.answer, t.part = kept.Seq, 0
	case *log.Assistant:
		t.flush() // the last words go out before the entry that replaces them
		t.answer = 0
	}
	t.publish(live.News{Seq: kept.Seq})
	return kept, nil
}

// hear takes a piece of an answer. Only its text goes out: neither what the model thinks nor what it gives to a tool.
func (t *telling) hear(e door.Event) {
	if e.Type != door.BlockText || e.Text == "" || t.seal == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.text.WriteString(e.Text); t.timer == nil {
		t.timer = time.AfterFunc(gatherFor, func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.timer = nil
			t.flush()
		})
	}
}

// flush sends what was gathered. The lock must be held.
func (t *telling) flush() {
	if t.text.Len() == 0 || t.answer == 0 {
		return
	}
	data, err := json.Marshal(live.Delta{Answer: t.answer, Part: t.part, Text: t.text.String()})
	t.text.Reset()
	if err != nil {
		return
	}
	t.part++
	t.publish(live.News{Delta: t.seal(data)})
}
