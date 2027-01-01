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
	owner, err := user(r)
	if err != nil {
		return run, nil, err
	}
	id, err := runID(r)
	if err != nil {
		return run, nil, err
	}
	if run, err = s.Table.Get(r.Context(), id, owner); err != nil {
		return run, nil, err
	}
	key, err := s.Table.Key(r.Context(), id, owner)
	if err != nil {
		return run, nil, err
	}
	store, err = s.Logs.Open(r.Context(), id, key)
	return run, store, err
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

// follow sends the entries that are there and then each new one. What it sends comes from the log alone; a message of the
// worker only says when to look.
func (s *Service) follow(w http.ResponseWriter, r *http.Request) error {
	last, err := after(r)
	if err != nil {
		return err
	}
	run, store, err := s.open(r)
	if err != nil {
		return err
	}
	// The client is heard of before the log is read, so that nothing falls in between.
	news := make(chan live.News, 1)
	leave, err := s.Live.SubscribePlain(live.Subject(run.ID), func(m queue.Message) {
		var n live.News
		if json.Unmarshal(m.Data, &n) != nil {
			return
		}
		select { // only the newest counts
		case <-news:
		default:
		}
		select {
		case news <- n:
		default:
		}
	})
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
	_ = s.relay(r.Context(), out, there, store, entries, last, news) // the answer has begun, so nobody can be told of an error
	return nil
}

func (s *Service) relay(ctx context.Context, out *stream, there func(context.Context) bool, store newsOf, entries []log.Entry, last uint64,
	news <-chan live.News) error {
	if err := out.send(": \n\n"); err != nil { // so that the client knows at once that it is heard
		return err
	}
	tick, end := time.NewTicker(pollEvery), time.NewTimer(streamFor)
	defer tick.Stop()
	defer end.Stop()
	holder := ""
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
		case n := <-news:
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
