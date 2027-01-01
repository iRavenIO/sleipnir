//go:build integration

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/rq"

	"github.com/iRavenIO/sleipnir/internal/api"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/log/objstore"
)

// The clients that the setting sleipnir.origin.clients names.
var scheduler, hooks = ids.New("kcl"), ids.New("kcl")

func forOrigin(origin, task string) string {
	return fmt.Sprintf(`{"task":"%s %s","instructions":"be brief","model":"m","limits":{"turns":3,"minutes":2,"model_calls":5},"ceiling_credits":25,`+
		`"origin":{"id":"%s","schedule":"sch_1","version":4,"confirmed_by":"usr_1","what_sha256":"ab"},"present":false,"marked":true,"tags":{"schedule":"sch_1"}}`,
		marker, task, origin)
}

// A run that a program starts because of something, its origin.
func TestOrigins(t *testing.T) {
	w := newWorld(t)
	w.migrate(t)
	w.base = w.service(t, API, w.env)
	keyOf := func(client string) string {
		return w.issuer.KeyWith(t, map[string]any{"client": client}, "sleipnir.run")
	}
	key := keyOf(scheduler)
	create := func(t *testing.T, key, origin, task string, header ...string) (int, map[string]any) {
		t.Helper()
		return w.ask(t, key, "POST", "/runs", forOrigin(origin, task), header...)
	}
	at := func(age time.Duration) string {
		return "fir_" + strings.ToLower(ulid.MustNew(ulid.Timestamp(time.Now().Add(-age)), ulid.DefaultEntropy()).String())
	}
	in := w.inside(t)

	t.Run("one origin gives one run", func(t *testing.T) {
		origin := ids.New("fir")
		status, first := create(t, key, origin, "first")
		if status != http.StatusCreated || first["origin"] != origin || first["state"] != "queued" {
			t.Fatalf("%d %v", status, first)
		}
		run := first["id"].(string)
		if status, again := create(t, key, origin, "another"); status != http.StatusOK || again["id"] != run {
			t.Errorf("a second try: %d %v", status, again)
		}
		store := got(in.Logs.Open(t.Context(), run, got(in.Table.Key(t.Context(), run, scheduler))(t)))(t)
		entries := got(store.Read(t.Context(), 1))(t)
		start, _ := entries[0].Body.(*log.Start)
		if start == nil || start.Origin == nil || *start.Origin != (log.Origin{ID: origin, Schedule: "sch_1", Version: 4, ConfirmedBy: "usr_1", WhatSHA256: "ab"}) ||
			start.Tags["schedule"] != "sch_1" || start.Person {
			t.Errorf("%+v", entries[0].Body)
		}
		if mark, _ := entries[1].Body.(*log.Mark); mark == nil || len(entries) != 2 {
			t.Errorf("the run does not start marked: %d entries", len(entries))
		}
		for name, c := range map[string]struct {
			key  string
			want int
		}{"its product": {key, 1}, "another key of its product": {keyOf(scheduler), 1}, "another product": {keyOf(hooks), 0}} {
			if status, page := w.ask(t, c.key, "GET", "/runs?origin="+origin, ""); status != http.StatusOK || len(page["runs"].([]any)) != c.want {
				t.Errorf("the run of an origin for %s: %d %v", name, status, page)
			}
		}

		// Another product has origins of its own.
		if status, a := w.ask(t, keyOf(hooks), "PUT", "/origins/"+origin+"/close", ""); status != http.StatusOK || a["closed"] != true {
			t.Errorf("%d %v", status, a)
		}
		for range 2 {
			status, a := w.ask(t, key, "PUT", "/origins/"+origin+"/close", "")
			if of, _ := a["run"].(map[string]any); status != http.StatusOK || of["id"] != run || of["state"] != "queued" {
				t.Errorf("a close after the run: %d %v", status, a)
			}
		}
		admin := w.issuer.Token(t, map[string]any{"role": "admin"})
		if status, a := w.ask(t, admin, "DELETE", "/runs/"+run, ""); status != http.StatusNoContent {
			t.Fatalf("%d %v", status, a)
		}
		if status, a := create(t, key, origin, "first"); status != http.StatusConflict || code(a) != "origin_closed" {
			t.Errorf("a create after the run was deleted: %d %v", status, a)
		}
	})

	t.Run("what is refused", func(t *testing.T) {
		for want, c := range map[string]struct {
			key, origin string
			header      []string
		}{
			"origin_not_allowed":                 {keyOf(ids.New("kcl")), ids.New("fir"), nil},
			"origin_too_old":                     {key, at(8*24*time.Hour + time.Minute), nil},
			"origin_too_early":                   {key, at(-11 * time.Minute), nil},
			"invalid_request":                    {key, "fir_1", nil},
			"invalid_request, with a key for it": {key, ids.New("fir"), []string{"Idempotency-Key", "one-two-three-four"}},
		} {
			if status, a := create(t, c.key, c.origin, "x", c.header...); fmt.Sprint(code(a)) != strings.Split(want, ",")[0] {
				t.Errorf("%s: %d %v", want, status, a)
			}
		}
		if status, a := w.ask(t, key, "PUT", "/origins/"+at(-11*time.Minute)+"/close", ""); code(a) != "origin_too_early" {
			t.Errorf("a close ahead of the clock: %d %v", status, a)
		}
		if status, a := create(t, key, at(7*24*time.Hour), "x"); status != http.StatusCreated {
			t.Errorf("seven days old: %d %v", status, a)
		}
	})

	// 1,000 times, or 200: each in a goroutine of its own, eight at once. A key may send 600 requests in a minute.
	side := func(t *testing.T, n int, one func(key string) error) {
		t.Helper()
		keys := make([]string, n/200+1)
		for i := range keys {
			keys[i] = keyOf(scheduler)
		}
		var all sync.WaitGroup
		turn := make(chan struct{}, 8)
		for i := range n {
			turn <- struct{}{}
			all.Go(func() {
				defer func() { <-turn }()
				if err := one(keys[i/200]); err != nil {
					t.Error(i, err)
				}
			})
		}
		all.Wait()
	}
	type answer struct {
		status int
		body   map[string]any
	}
	both := func(a, b func() (int, map[string]any)) (x, y answer) {
		var two sync.WaitGroup
		two.Go(func() { x.status, x.body = a() })
		two.Go(func() { y.status, y.body = b() })
		two.Wait()
		return x, y
	}

	t.Run("two creates at the same moment", func(t *testing.T) {
		side(t, 200, func(key string) error {
			origin := ids.New("fir")
			send := func() (int, map[string]any) { return create(t, key, origin, "x") }
			a, b := both(send, send)
			if a.status+b.status != http.StatusOK+http.StatusCreated || a.body["id"] != b.body["id"] {
				return fmt.Errorf("%v %v", a, b)
			}
			return nil
		})
	})

	t.Run("a create and a close at the same moment", func(t *testing.T) {
		var began, closed atomic.Int64
		// The close waits longer after each one that came first, and shorter after one that came late. So it meets the create
		// in its last writes, however fast the machine is.
		var wait atomic.Int64
		wait.Store(int64(20 * time.Millisecond))
		side(t, 1000, func(key string) error {
			origin := ids.New("fir")
			a, b := both(func() (int, map[string]any) { return create(t, key, origin, "x") },
				func() (int, map[string]any) {
					time.Sleep(time.Duration(rand.Int64N(2 * max(wait.Load(), int64(time.Millisecond)))))
					return w.ask(t, key, "PUT", "/origins/"+origin+"/close", "")
				})
			of, _ := b.body["run"].(map[string]any)
			switch {
			case a.status == http.StatusCreated && of["id"] == a.body["id"]:
				began.Add(1)
				wait.Add(-int64(2 * time.Millisecond))
			case code(a.body) == "origin_closed" && b.body["closed"] == true:
				closed.Add(1)
				wait.Add(int64(2 * time.Millisecond))
			default:
				return fmt.Errorf("the create %v, the close %v", a, b)
			}
			return nil
		})
		if t.Logf("%d runs, %d closed", began.Load(), closed.Load()); min(began.Load(), closed.Load()) < 100 {
			t.Error("one of the two always came first")
		}
		w.onlyRuns(t)
	})

	t.Run("the service is killed after each write", func(t *testing.T) {
		for _, closes := range []bool{false, true} {
			for n := int64(1); ; n++ {
				origin := ids.New("fir")
				k := &killer{Objects: w.objects}
				k.left.Store(n)
				answered := k.create(t, w, key, origin)
				if answered {
					if n < 5 {
						t.Fatalf("a create has only %d writes", n-1)
					}
					t.Logf("%d writes", n-1)
					break
				}
				if closes {
					status, a := w.ask(t, key, "PUT", "/origins/"+origin+"/close", "")
					if of, _ := a["run"].(map[string]any); status != http.StatusOK || a["closed"] != true && of == nil {
						t.Errorf("killed after write %d: the close gives %d %v", n, status, a)
					} else if status, _ := create(t, key, origin, "x"); (status == http.StatusOK) != (of != nil) {
						t.Errorf("killed after write %d: a create after the close %v gives %d", n, a, status)
					}
					continue
				}
				status, a := create(t, key, origin, "second")
				if status != http.StatusOK || a["state"] != "queued" {
					t.Fatalf("killed after write %d: %d %v", n, status, a)
				}
				run := a["id"].(string)
				store := got(in.Logs.Open(t.Context(), run, got(in.Table.Key(t.Context(), run, scheduler))(t)))(t)
				entries, items := got(store.Read(t.Context(), 1))(t), got(store.Items(t.Context()))(t)
				starts := 0
				for _, e := range entries {
					if _, ok := e.Body.(*log.Start); ok {
						starts++
					}
				}
				if starts != 1 || len(items) != 1 {
					t.Errorf("killed after write %d: %d starts, and the task %d times", n, starts, len(items))
				}
				if got := w.query(t, "SELECT COUNT(*) FROM sleipnir_runs WHERE origin_id = '"+origin+"' AND phase = 'open' AND state = 'queued'"); fmt.Sprint(got[0][0]) != "1" {
					t.Errorf("killed after write %d: no worker can take it", n)
				}
			}
		}
		w.onlyRuns(t)
	})

	t.Run("a create that broke off an hour ago frees its origin", func(t *testing.T) {
		origin := ids.New("fir")
		k := &killer{Objects: w.objects}
		k.left.Store(2)
		k.create(t, w, key, origin)
		got(w.db.Exec(t.Context(), rq.Stmt{SQL: "UPDATE sleipnir_runs SET created_at = 0 WHERE origin_id = ?", Args: []any{origin}}))(t)
		must(t, in.Sweep(t.Context()))
		if status, a := create(t, key, origin, "x"); status != http.StatusCreated {
			t.Errorf("%d %v", status, a)
		}
		w.onlyRuns(t)
	})

	t.Run("a closed origin is forgotten after 30 days", func(t *testing.T) {
		origin := ids.New("fir")
		w.ask(t, key, "PUT", "/origins/"+origin+"/close", "")
		later := &runs.Table{DB: w.db, Tenant: w.issuer.Tenant, Clock: daysAhead{days: 29}}
		count := func() string {
			return fmt.Sprint(w.query(t, "SELECT COUNT(*) FROM sleipnir_origins WHERE id = '"+origin+"'")[0][0])
		}
		got(later.Leftover(t.Context()))(t)
		if count() != "1" {
			t.Error("it is gone after 29 days")
		}
		later.Clock = daysAhead{days: 31}
		got(later.Leftover(t.Context()))(t)
		if count() != "0" {
			t.Error("it is there after 31 days")
		}
	})
}

type daysAhead struct {
	clock.System
	days int
}

func (d daysAhead) Now() time.Time { return d.System.Now().AddDate(0, 0, d.days) }

// onlyRuns fails if an object is left of a run that has no row, or if a run is not open.
func (w *world) onlyRuns(t *testing.T) {
	t.Helper()
	there := map[string]bool{}
	for _, row := range w.query(t, "SELECT id, phase FROM sleipnir_runs") {
		there[row[0].(string)] = true
		if row[1] != "open" {
			t.Errorf("%v is %v", row[0], row[1])
		}
	}
	lost := map[string]bool{}
	for after := ""; ; {
		page := got(w.objects.List(t.Context(), "", after))(t)
		if len(page) == 0 {
			break
		}
		for _, o := range page {
			if run, _, _ := strings.Cut(o.Key, "/"); !there[run] && !strings.HasSuffix(o.Key, "/") {
				lost[run] = true
			}
			after = o.Key
		}
	}
	if len(lost) != 0 {
		t.Errorf("objects are left of %d runs that are gone", len(lost))
	}
}

// killer is the end of the service right after one of its writes: that write is done, nobody hears of it, and nothing
// that the service does later has an effect.
type killer struct {
	objstore.Objects
	left atomic.Int64
	end  context.CancelFunc
}

var errDead = errors.New("the service is dead")

// write does one write, unless the service is dead, and tells whether it lives on.
func (k *killer) write(do func()) bool {
	left := k.left.Add(-1)
	if left >= 0 {
		do()
	}
	if left <= 0 {
		k.end()
		return false
	}
	return true
}

func (k *killer) PutIfAbsent(_ context.Context, key string, r io.Reader, size int64) (won bool, err error) {
	if !k.write(func() { won, err = k.Objects.PutIfAbsent(context.Background(), key, r, size) }) {
		return false, errDead
	}
	return won, err
}

func (k *killer) Put(_ context.Context, key string, r io.Reader, size int64) (err error) {
	if !k.write(func() { err = k.Objects.Put(context.Background(), key, r, size) }) {
		return errDead
	}
	return err
}

func (k *killer) Delete(_ context.Context, key string) (err error) {
	if !k.write(func() { err = k.Objects.Delete(context.Background(), key) }) {
		return errDead
	}
	return err
}

// create sends a create to a service that is killed, and tells whether the create came to its end before.
func (k *killer) create(t *testing.T, w *world, key, origin string) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	k.end = cancel
	one, _, _ := strings.Cut(w.stack.Var("ODIN_SLEIPNIR_DB_URL"), ",") // any node of the database takes a write
	node := got(url.Parse(one))(t)
	// The database behind the service, which counts the writes too.
	between := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		send := func() {
			req, _ := http.NewRequest(r.Method, node.Scheme+"://"+node.Host+r.URL.RequestURI(), bytes.NewReader(body))
			req.Header = r.Header.Clone()
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				rw.WriteHeader(http.StatusBadGateway)
				return
			}
			defer res.Body.Close()
			answer, _ := io.ReadAll(res.Body)
			rw.WriteHeader(res.StatusCode)
			_, _ = rw.Write(answer)
		}
		if strings.HasPrefix(r.URL.Path, "/db/query") {
			send()
			return
		}
		k.write(send)
	}))
	defer between.Close()

	s, through := w.inside(t), got(url.Parse(between.URL))(t)
	through.User = node.User
	s.Table = &runs.Table{DB: got(rq.Open(through.String()))(t), Tenant: w.issuer.Tenant, Clock: clock.System{}}
	s.Logs.Objects = func(context.Context) (objstore.Objects, error) { return k, nil }
	s.Queue, s.Tools, s.Program = nobodyHears{}, tools, "test"
	s.Defaults = func() api.Defaults {
		return api.Defaults{Model: "m", Door: "openai_chat", Limits: log.Limits{Turns: 20, Minutes: 20, ModelCalls: 20},
			Products: map[string]string{scheduler: "dagr"}, Policy: rules}
	}
	rt := authz.NewRouter(authz.Deps{Limits: httpx.Limits{Product: product, Cache: w.stack.Cache(), Clock: clock.System{}}, BaseURL: w.issuer.Base,
		InstallState: func(context.Context) (string, error) { return "installed", nil }, Verifier: w.issuer.Verifier()})
	s.Register(rt)
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/sleipnir/v1/runs", strings.NewReader(forOrigin(origin, "x")))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	a := httptest.NewRecorder()
	rt.Public().ServeHTTP(a, r)
	if ctx.Err() != nil {
		return false
	}
	var made map[string]any
	if err := json.Unmarshal(a.Body.Bytes(), &made); err != nil || a.Code != http.StatusCreated {
		t.Fatalf("a create that nobody disturbs: %d %s", a.Code, a.Body)
	}
	return true
}

type nobodyHears struct{}

func (nobodyHears) Publish(context.Context, string, queue.Actor, any) error { return nil }
