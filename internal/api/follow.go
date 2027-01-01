package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/queue"

	"github.com/iRavenIO/sleipnir/internal/live"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/log/objstore"
)

const (
	// maxEntries is how many entries one answer has.
	maxEntries = 200
	// pollEvery is how often a stream looks at the log when nobody tells it anything.
	pollEvery = 10 * time.Second
	// slowAfter is how long a client may take for one event before it has fallen behind.
	slowAfter = 30 * time.Second
	// cutAfter is how long a client may read nothing at all.
	cutAfter = 5 * time.Minute
	// streamFor is how long a stream lasts. Then the client comes again, and shows its token again.
	streamFor = 10 * time.Minute
)

// Listener hears what a worker tells. *queue.Conn is one.
type Listener interface {
	SubscribePlain(subject string, h func(m queue.Message)) (func(), error)
}

// newsOf is a log that somebody else writes.
type newsOf interface {
	News(ctx context.Context) ([]log.Entry, error)
}

// open opens the log of a run of the caller.
func (s *Service) open(r *http.Request) (run runs.Run, store *objstore.Store, err error) {
	run, _, store, err = s.openWithKey(r)
	return run, store, err
}

func (s *Service) openWithKey(r *http.Request) (run runs.Run, key string, store *objstore.Store, err error) {
	owner, err := user(r)
	if err != nil {
		return run, "", nil, err
	}
	id, err := runID(r)
	if err != nil {
		return run, "", nil, err
	}
	if run, err = s.Table.Get(r.Context(), id, owner); err != nil {
		return run, "", nil, err
	}
	if key, err = s.Table.Key(r.Context(), id, owner); err != nil {
		return run, "", nil, err
	}
	store, err = s.Logs.Open(r.Context(), id, key)
	return run, key, store, err
}

// after reads from which number on the caller wants the entries. A client that comes again names the last one it has in
// the header that a browser sends by itself.
func after(r *http.Request) (uint64, error) {
	text := r.URL.Query().Get("after")
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		text = last
	}
	if text == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(text, 10, 63)
	if err != nil {
		return 0, httpx.Invalid("after")
	}
	return n, nil
}

func (s *Service) events(w http.ResponseWriter, r *http.Request) error {
	from, err := after(r)
	if err != nil {
		return err
	}
	_, store, err := s.open(r)
	if err != nil {
		return err
	}
	entries, err := store.Read(r.Context(), from+1)
	if err != nil {
		return err
	}
	var next any
	if len(entries) > maxEntries {
		entries = entries[:maxEntries]
		next = entries[maxEntries-1].Seq
	}
	lines := []json.RawMessage{}
	for _, e := range entries {
		line, err := log.MarshalEntry(e)
		if err != nil {
			return err
		}
		lines = append(lines, line)
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"entries": lines, "next_after": next})
}

func (s *Service) blob(w http.ResponseWriter, r *http.Request) error {
	sum := r.PathValue("sha256")
	if log.CheckDigest(sum) != nil {
		return errs.New("not_found")
	}
	_, store, err := s.open(r)
	if err != nil {
		return err
	}
	data, err := store.GetBlob(r.Context(), sum, 0, -1)
	if errors.Is(err, log.ErrNotFound) {
		return errs.New("not_found")
	}
	if err != nil {
		return err
	}
	// A tool or a model wrote it, so a browser must not take it for a page of this address.
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", "attachment")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	_, err = w.Write(data)
	return err
}

// stream writes events to one client.
type stream struct {
	w      http.ResponseWriter
	behind bool // one event took too long
}

func (s *stream) send(text string) error {
	c := http.NewResponseController(s.w)
	began := time.Now()
	if err := c.SetWriteDeadline(began.Add(cutAfter)); err != nil {
		return err
	}
	if _, err := s.w.Write([]byte(text)); err != nil {
		return err
	}
	err := c.Flush()
	s.behind = s.behind || time.Since(began) > slowAfter
	return err
}

// event writes an event. Only an entry has an id, which is its number.
func (s *stream) event(name, id string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if id != "" {
		id = "id: " + id + "\n"
	}
	return s.send(fmt.Sprintf("%sevent: %s\ndata: %s\n\n", id, name, b))
}

// gap says that the stream ends here although there may be more, which the client finds behind the entry after.
func (s *stream) gap(after uint64) error {
	return s.event("gap", "", map[string]any{"type": "gap", "after": after})
}

// heard is what the worker tells while a client follows its run.
type heard struct {
	news   chan live.News // only the newest counts
	deltas chan live.Delta
	open   func(sealed []byte) ([]byte, error)
}

// hear must not block. A part that finds no room is lost, and then the rest of its answer is not sent either.
func (h *heard) hear(m queue.Message) {
	var n live.News
	if json.Unmarshal(m.Data, &n) != nil {
		return
	}
	if n.Delta != nil {
		var d live.Delta
		if data, err := h.open(n.Delta); err != nil || json.Unmarshal(data, &d) != nil {
			return
		}
		select {
		case h.deltas <- d:
		default:
		}
		return
	}
	select {
	case <-h.news:
	default:
	}
	select {
	case h.news <- n:
	default:
	}
}

// follow sends the entries that are there and then each new one. An entry comes from the log alone; a message of the
// worker only says when to look. The text of an answer that is still arriving comes from the worker.
func (s *Service) follow(w http.ResponseWriter, r *http.Request) error {
	last, err := after(r)
	if err != nil {
		return err
	}
	run, key, store, err := s.openWithKey(r)
	if err != nil {
		return err
	}
	// The client is heard of before the log is read, so that nothing falls in between.
	worker := &heard{news: make(chan live.News, 1), deltas: make(chan live.Delta, 256)}
	if _, worker.open, err = s.Logs.Live(r.Context(), run.ID, key); err != nil {
		return err
	}
	leave, err := s.Live.SubscribePlain(live.Subject(run.ID), worker.hear)
	if err != nil {
		leave = func() {} // the log is looked at all the same
	}
	defer leave()
	entries, err := store.Read(r.Context(), last+1)
	if err != nil {
		return err
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	out := &stream{w: w}
	// Otherwise the next request on this connection would have the deadline of the last event.
	defer func() { _ = http.NewResponseController(w).SetWriteDeadline(time.Time{}) }()
	there := func(ctx context.Context) bool {
		_, err := s.Table.Get(ctx, run.ID, run.User)
		return !errs.Is(err, "not_found")
	}
	_ = s.relay(r.Context(), out, there, store, entries, last, worker) // the answer has begun, so nobody can be told of an error
	return nil
}

func (s *Service) relay(ctx context.Context, out *stream, there func(context.Context) bool, store newsOf, entries []log.Entry, last uint64,
	worker *heard) error {
	if err := out.send(": \n\n"); err != nil { // so that the client knows at once that it is heard
		return err
	}
	tick, end := time.NewTicker(pollEvery), time.NewTimer(streamFor)
	defer tick.Stop()
	defer end.Stop()
	holder, said := "", saying{}
	for {
		for _, e := range entries {
			line, err := log.MarshalEntry(e)
			if err != nil {
				return err
			}
			if err := out.event("entry", strconv.FormatUint(e.Seq, 10), map[string]any{"type": "entry", "entry": json.RawMessage(line)}); err != nil {
				return err
			}
			last = e.Seq
			said.entry(e)
			if out.behind {
				return out.gap(last)
			}
		}
		// A question that came and went meanwhile needs no answer.
		for _, q := range questions(entries) {
			if err := out.event("ask", "", struct {
				Type string `json:"type"`
				question
			}{"ask", q}); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.Stopping:
			return out.gap(last)
		case <-end.C:
			return out.gap(last)
		case d := <-worker.deltas:
			entries = nil
			if err := said.send(out, d); err != nil {
				return err
			}
			if out.behind {
				return out.gap(last)
			}
			continue
		case n := <-worker.news:
			// The words of an answer come before the entry that replaces them.
			for more := true; more; {
				select {
				case d := <-worker.deltas:
					if err := said.send(out, d); err != nil {
						return err
					}
				default:
					more = false
				}
			}
			if holder != "" && n.Holder != holder {
				return out.gap(last)
			}
			holder = n.Holder
			if n.Seq <= last {
				entries = nil
				continue
			}
		case <-tick.C:
			// Also so that a proxy does not take the stream for a dead one.
			if err := out.send(": \n\n"); err != nil {
				return err
			}
			if !there(ctx) {
				return nil // the run was removed
			}
		}
		var err error
		if entries, err = store.News(ctx); err != nil {
			return errors.Join(err, out.gap(last))
		}
	}
}

// saying is the answer whose text a client gets while it arrives.
type saying struct {
	answer uint64
	part   int    // the next one
	over   uint64 // the last entry that ended an answer
}

func (s *saying) entry(e log.Entry) {
	switch e.Body.(type) {
	case *log.Assistant, *log.End:
		s.over = e.Seq
	}
}

// send passes a part on if the client has all that stands before it. A client that came in the middle of an answer waits
// for the entry.
func (s *saying) send(out *stream, d live.Delta) error {
	if d.Answer != s.answer && d.Part == 0 {
		s.answer, s.part = d.Answer, 0
	}
	if d.Answer != s.answer || d.Part != s.part || d.Answer < s.over {
		return nil
	}
	s.part++
	return out.event("delta", "", map[string]any{"type": "delta", "answer": d.Answer, "text": d.Text})
}
