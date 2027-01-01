package api

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/sleipnir/internal/live"
	"github.com/iRavenIO/sleipnir/log"
)

// client is the other side of a stream. It takes that long for each event with an entry.
type client struct {
	bytes.Buffer
	slow time.Duration
}

func (c *client) Header() http.Header              { return http.Header{} }
func (c *client) WriteHeader(int)                  {}
func (c *client) FlushError() error                { return nil }
func (c *client) SetWriteDeadline(time.Time) error { return nil }

func (c *client) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("event: entry")) {
		time.Sleep(c.slow)
	}
	return c.Buffer.Write(b)
}

// written is a log that grows on its own.
type written struct {
	entries atomic.Int64
	read    int64
}

func (w *written) News(context.Context) (out []log.Entry, _ error) {
	for ; w.read < w.entries.Load(); w.read++ {
		out = append(out, entry(int(w.read)+1))
	}
	return out, nil
}

func entry(n int) log.Entry {
	e := log.NewEntry(time.Now(), &log.ModelStart{Call: n})
	e.Seq = uint64(n)
	return e
}

// followed runs a stream until it ends by itself or the time is over, and gives the names of its events.
func followed(t *testing.T, c *client, lasts time.Duration, do func(w *written, news chan live.News, stop, gone chan struct{})) (events []string, all string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), lasts)
	defer cancel()
	w, news, stop, gone := &written{read: 2}, make(chan live.News), make(chan struct{}), make(chan struct{})
	w.entries.Store(2)
	go do(w, news, stop, gone)
	there := func(context.Context) bool {
		select {
		case <-gone:
			return false
		default:
			return true
		}
	}
	_ = (&Service{Stopping: stop}).relay(ctx, &stream{w: c}, there, w, []log.Entry{entry(1), entry(2)}, 0, news)
	for line := range strings.Lines(c.String()) {
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			events = append(events, strings.TrimSpace(name))
		}
	}
	return events, c.String()
}

func TestFollow(t *testing.T) {
	nothing := func(*written, chan live.News, chan struct{}, chan struct{}) {}
	for name, c := range map[string]struct {
		slow, lasts time.Duration
		do          func(w *written, news chan live.News, stop, gone chan struct{})
		want        string
		last        string // what the last event holds
	}{
		"what is there": {lasts: time.Minute, do: nothing, want: "entry entry", last: `"seq":2`},
		"a message of the worker": {lasts: time.Second, want: "entry entry entry", last: `"seq":3`,
			do: func(w *written, news chan live.News, _, _ chan struct{}) {
				w.entries.Store(3)
				news <- live.News{Holder: "a", Seq: 3}
			}},
		"a message that got lost": {lasts: pollEvery + time.Second, want: "entry entry entry", last: `"seq":3`,
			do: func(w *written, _ chan live.News, _, _ chan struct{}) { w.entries.Store(3) }},
		"another holder": {lasts: time.Second, want: "entry entry entry gap", last: `"after":3`,
			do: func(w *written, news chan live.News, _, _ chan struct{}) {
				w.entries.Store(3)
				news <- live.News{Holder: "a", Seq: 3}
				news <- live.News{Holder: "b", Seq: 4}
			}},
		"a slow client":       {slow: slowAfter + time.Second, lasts: time.Hour, do: nothing, want: "entry gap", last: `"after":1`},
		"the service ends":    {lasts: time.Hour, want: "entry entry gap", last: `"after":2`, do: func(_ *written, _ chan live.News, stop, _ chan struct{}) { time.Sleep(time.Second); close(stop) }},
		"the run was removed": {lasts: time.Hour, want: "entry entry", do: func(_ *written, _ chan live.News, _, gone chan struct{}) { close(gone) }},
		"a long time":         {lasts: time.Hour, do: nothing, want: "entry entry gap", last: `"after":2`},
	} {
		synctest.Test(t, func(t *testing.T) {
			events, all := followed(t, &client{slow: c.slow}, c.lasts, c.do)
			if strings.Join(events, " ") != c.want || !strings.Contains(all[strings.LastIndex(all, "event: "):], c.last) {
				t.Errorf("%s: %v\n%s", name, events, all)
			}
		})
	}
}

func TestAfter(t *testing.T) {
	for _, c := range []struct {
		query, header string
		want          uint64
		ok            bool
	}{{"", "", 0, true}, {"?after=7", "", 7, true}, {"?after=7", "9", 9, true}, {"?after=-1", "", 0, false}, {"?after=x", "", 0, false}} {
		r, _ := http.NewRequest(http.MethodGet, "/"+c.query, nil)
		r.Header.Set("Last-Event-ID", c.header)
		if got, err := after(r); got != c.want || (err == nil) != c.ok {
			t.Errorf("%+v: %d %v", c, got, err)
		}
	}
}
