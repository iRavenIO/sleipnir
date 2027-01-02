//go:build integration

package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/iRavenIO/odin/pkg/sealer"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/standin"
	"github.com/iRavenIO/sleipnir/internal/cred"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/internal/trace"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/log/objstore"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

// With this variable the test program is a worker whose runs have the tools of this test. It names a folder.
const asWorker = "SLEIPNIR_TEST_AS_WORKER"

func TestMain(m *testing.M) {
	if address := os.Getenv(asProgram); address != "" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		err := beProgram(ctx, address)
		stop()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if dir := os.Getenv(asWorker); dir != "" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		err := run(ctx, Work, func(p *program) error {
			if err := p.settings.Start(ctx, p.cache, p.queue); err != nil {
				return err
			}
			for !p.settings.Ready() && ctx.Err() == nil {
				time.Sleep(20 * time.Millisecond)
			}
			w := p.newWorker()
			equip := w.Equip
			w.Equip = func(ctx context.Context, got runs.Taken, start *log.Start, store log.Store, spans *trace.Run) (loop.Config, error) {
				cfg, err := equip(ctx, got, start, store, spans)
				cfg.Tools, cfg.Policy.Tools = testTools(dir), policy.Tools{Allow: []string{"send", "look"}}
				return cfg, err
			}
			w.Run(ctx)
			return nil
		})
		stop()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// testTools write down each time that they run. While there is a file hold in the folder, they do not come back.
func testTools(dir string) []tool.Tool {
	var bench testtools.Bench
	do := func(name string) testtools.Func {
		return func(ctx context.Context, _ int, _ tool.Call) (tool.Result, error) {
			f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				return tool.Result{}, err
			}
			_, _ = f.WriteString("x")
			_ = f.Close()
			for {
				if _, err := os.Stat(filepath.Join(dir, "hold")); err != nil {
					return tool.Result{Text: "done"}, nil
				}
				select {
				case <-ctx.Done():
					return tool.Result{}, ctx.Err()
				case <-time.After(20 * time.Millisecond):
				}
			}
		}
	}
	return []tool.Tool{bench.New("send", log.EffectOnce, do("send")), bench.New("pay", log.EffectOnce, do("pay")), bench.New("look", log.EffectRead, do("look"))}
}

// answer is one of the model. says and calls make one.
func answer(finish, delta string) standin.Step {
	chunk := `data: {"id":"c","object":"chat.completion.chunk","created":1767225600,"model":"m","choices":[{"index":0,"delta":%s,"logprobs":null,"finish_reason":%s}],"usage":null}` + "\n\n"
	return standin.Step{Stream: []byte(fmt.Sprintf(chunk, delta, "null") + fmt.Sprintf(chunk, "{}", `"`+finish+`"`) +
		`data: {"id":"c","object":"chat.completion.chunk","created":1767225600,"model":"m","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":5,"total_tokens":35}}` + "\n\ndata: [DONE]\n\n")}
}

func says() standin.Step { return answer("stop", `{"role":"assistant","content":"Done."}`) }

func calls(names ...string) standin.Step {
	var all []string
	for i, name := range names {
		all = append(all, fmt.Sprintf(`{"index":%d,"id":"%s","type":"function","function":{"name":%q,"arguments":"{}"}}`, i, ids.New("call"), name))
	}
	return answer("tool_calls", `{"role":"assistant","content":null,"tool_calls":[`+strings.Join(all, ",")+`]}`)
}

// scene is a tenant of its own, so that scenes can run side by side.
type scene struct {
	*world
	tenant, dir string
	user        string // whose runs these are
	model       *standin.Server
	saga        *saga
	table       *runs.Table
	creds       *cred.Keeper
	logs        *runs.Logs
	store       *blob.Store
	env         []string
}

func (w *world) scene(t *testing.T, steps ...standin.Step) *scene {
	t.Helper()
	s := &scene{world: w, tenant: ids.New("tnt"), user: ids.New("usr"), dir: t.TempDir(), model: standin.New(steps...)}
	mux := http.NewServeMux()
	s.saga = &saga{from: map[string]bool{}}
	mux.Handle("/saga/v1/spans", s.saga)
	mux.Handle("/huginn/", http.StripPrefix("/huginn", s.model))
	w.heimdall.on(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	s.store = w.open(t, s.tenant)
	keys := got(sealer.OpenWithTokenFile(w.stack.Var("ODIN_KEYSERVICE_URL"), w.tokenFile("api"), w.stack.Name()))(t)
	s.table = &runs.Table{DB: w.db, Tenant: s.tenant, Clock: clock.System{}}
	s.creds = w.keeper(s.table, keys, server.URL)
	s.logs = &runs.Logs{Objects: func(context.Context) (objstore.Objects, error) { return s.store, nil }, Keys: keys, Tenant: s.tenant}
	s.env = append(slices.Clone(w.env), "ODIN_TENANT_ID="+s.tenant, "ODIN_BASE_URL="+server.URL, "ODIN_KEYSERVICE_TOKEN_FILE="+w.tokenFile("work"), asWorker+"="+s.dir)
	t.Cleanup(func() {
		for after := ""; ; {
			page := got(s.store.List(context.Background(), "", after))(t)
			if len(page) == 0 {
				return
			}
			for _, o := range page {
				must(t, s.store.Delete(context.Background(), o.Key))
				after = o.Key
			}
		}
	})
	return s
}

// create does what the service api does, with the tools of this test. It sends no message, as if the queue had lost it.
func (s *scene) create(t *testing.T) string { return s.createWith(t, loop.Create{}) }

func (s *scene) createWith(t *testing.T, c loop.Create) string {
	t.Helper()
	ctx, id := t.Context(), log.NewRunID()
	key := got(s.logs.NewKey(ctx, id))(t)
	must(t, s.table.Make(ctx, id, s.user, key))
	must(t, s.creds.Begin(ctx, id, "a token of the user"))
	store := got(s.logs.Open(ctx, id, key))(t)
	c.Run, c.Model, c.Door, c.Task, c.Person = id, "m", "openai_chat", "Go.", true
	got(loop.Start(ctx, loop.Config{Store: store, Keeper: &log.MemoryKeeper{}, Door: nobody{}, Tools: testTools(s.dir), MaxTokens: 1, Program: "test"},
		c))(t)
	must(t, s.table.Open(ctx, id))
	return id
}

// rules is the policy of the runs of clients.
const rules = `{"agent":{"model":{"allow":["m","another-model"]},"tools":{"allow":["send"]}}}`

// createForClient is create for a client, whose run has an origin.
func (s *scene) createForClient(t *testing.T) (id, origin string) {
	t.Helper()
	ctx := t.Context()
	id, origin, s.user = log.NewRunID(), ids.New("evd"), ids.New("kcl")
	key := got(s.logs.NewKey(ctx, id))(t)
	must(t, s.table.MakeForOrigin(ctx, id, s.user, key, 25, runs.Origin{Product: "hooks", ID: origin}))
	store := got(s.logs.Open(ctx, id, key))(t)
	sum := got(store.PutBlob(ctx, []byte(rules)))(t)
	got(loop.Start(ctx, loop.Config{Store: store, Keeper: &log.MemoryKeeper{}, Door: nobody{}, Tools: testTools(s.dir), MaxTokens: 1, Program: "test"},
		loop.Create{Run: id, Model: "m", Door: "openai_chat", Task: marker, Origin: &log.Origin{ID: origin}, Tags: map[string]string{"hook": "hok_1"},
			Policies: []string{sum}}))(t)
	must(t, s.table.Open(ctx, id))
	return id, origin
}

// worker starts a worker and gives its process.
func (s *scene) worker(t *testing.T, env ...string) *os.Process {
	t.Helper()
	cmd := exec.Command(got(os.Executable())(t), "-test.run=^$")
	out := &output{}
	cmd.Env, cmd.Stdout, cmd.Stderr = append(slices.Clone(s.env), env...), out, out
	must(t, cmd.Start())
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-ended:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			t.Error("a worker does not end")
		}
		if t.Failed() {
			t.Logf("a worker said: %s", out)
		}
	})
	return cmd.Process
}

func (s *scene) row(t *testing.T, id string) runs.Run {
	t.Helper()
	return got(s.table.Get(t.Context(), id, s.user))(t)
}

func (s *scene) until(t *testing.T, within time.Duration, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(within); !is(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %v: %s", within, what)
		}
	}
}

func (s *scene) becomes(t *testing.T, id, state, cause string, within time.Duration) {
	t.Helper()
	s.until(t, within, state+" "+cause, func() bool { r := s.row(t, id); return r.State == state && r.Cause == cause })
}

func (s *scene) runs(name string) int {
	b, _ := os.ReadFile(filepath.Join(s.dir, name))
	return len(b)
}

func (s *scene) hold(t *testing.T) func() {
	at := filepath.Join(s.dir, "hold")
	must(t, os.WriteFile(at, nil, 0o600))
	return func() { must(t, os.Remove(at)) }
}

func (s *scene) entries(t *testing.T, id string) []log.Entry {
	t.Helper()
	store := got(s.logs.Open(t.Context(), id, got(s.table.Key(t.Context(), id, s.user))(t)))(t)
	return got(store.Read(t.Context(), 1))(t)
}

func outcomes(entries []log.Entry) (out []log.Outcome) {
	for _, e := range entries {
		if end, ok := e.Body.(*log.ToolEnd); ok {
			out = append(out, end.Outcome)
		}
	}
	return out
}

// copyOf gives the objects of a run as they are, and the way to put them back.
func (s *scene) copyOf(t *testing.T, id string) (putBack func()) {
	t.Helper()
	ctx, was := t.Context(), map[string][]byte{}
	for _, name := range s.names(t, id) {
		r := got(s.store.Get(ctx, name))(t)
		was[name] = got(io.ReadAll(r))(t)
		_ = r.Close()
	}
	return func() {
		for _, name := range s.names(t, id) {
			must(t, s.store.Delete(ctx, name))
		}
		for name, data := range was {
			must(t, s.store.Put(ctx, name, bytes.NewReader(data), int64(len(data))))
		}
	}
}

func (s *scene) names(t *testing.T, id string) (out []string) {
	t.Helper()
	for after := ""; ; {
		page := got(s.store.List(t.Context(), id+"/", after))(t)
		if len(page) == 0 {
			return out
		}
		for _, o := range page {
			out, after = append(out, o.Key), o.Key
		}
	}
}

func (s *scene) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	got(s.db.Exec(t.Context(), rq.Stmt{SQL: sql, Args: args}))(t)
}

// wire is a way to a store that the test can cut.
type wire struct {
	net.Listener
	to string

	mu    sync.Mutex
	cut   bool
	conns []net.Conn
}

// through gives an address that leads to the first one of a store, and the wire.
func through(t *testing.T, address string) (string, *wire) {
	t.Helper()
	first, _, _ := strings.Cut(address, ",")
	u := got(url.Parse(first))(t)
	w := &wire{Listener: got(net.Listen("tcp", "127.0.0.1:0"))(t), to: u.Host}
	t.Cleanup(func() { _ = w.Close(); w.set(true) })
	go func() {
		for {
			in, err := w.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", w.to)
			w.mu.Lock()
			if err != nil || w.cut {
				_ = in.Close()
				if err == nil {
					_ = out.Close()
				}
				w.mu.Unlock()
				continue
			}
			w.conns = append(w.conns, in, out)
			w.mu.Unlock()
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
			go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
		}
	}()
	u.Host = w.Addr().String()
	return u.String(), w
}

func (w *wire) set(cut bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cut = cut; cut {
		for _, c := range w.conns {
			_ = c.Close()
		}
		w.conns = nil
	}
}

func TestWorkers(t *testing.T) {
	w := newWorld(t)
	w.migrate(t)
	t.Run("scenes", func(t *testing.T) {
		side := func(name string, f func(t *testing.T)) {
			t.Run(name, func(t *testing.T) { t.Parallel(); f(t) })
		}

		side("from the request to the end", func(t *testing.T) {
			s := w.scene(t, says())
			env := append(slices.Clone(w.env), "ODIN_BASE_URL="+s.variable("ODIN_BASE_URL"), "ODIN_KEYSERVICE_TOKEN_FILE="+w.tokenFile("work"))
			base := w.service(t, API, w.env)
			nc := got(nats.Connect(w.stack.Var("ODIN_QUEUE_URL")))(t)
			t.Cleanup(nc.Close)
			told := got(nc.SubscribeSync("odin.live.sleipnir.>"))(t)
			events := got(nc.SubscribeSync("odin.sleipnir.>"))(t)
			must(t, nc.Flush())
			me := w.issuer.Token(t, nil)
			status, made := ask(t, base, me, "POST", "/runs", `{"task":"`+marker+`"}`)
			if status != http.StatusCreated {
				t.Fatalf("%d %v", status, made)
			}
			id := made["id"].(string)
			_ = openStream(t, base, me, id, "") // nobody reads this one, and the run does not wait for it
			following := openStream(t, base, me, id, "")
			w.service(t, Work, env)
			live, text := eventsOf(t, following)
			if text != "Done." {
				t.Errorf("before its entry came %q", text)
			}
			var now map[string]any
			s.until(t, 15*time.Second, "the end", func() bool {
				_, now = ask(t, base, me, "GET", "/runs/"+id, "")
				return now["state"] == runs.Ended
			})
			if counts := now["counts"].(map[string]any); now["cause"] != loop.CauseDone || counts["model_calls"] != 1.0 {
				t.Errorf("%v", now)
			}
			if sent := s.model.Requests(); len(sent) != 1 || sent[0].Header.Get("Authorization") != "Bearer "+ofRun+"-"+id || sent[0].Header.Get("odin-tag-run") != id {
				t.Errorf("%d requests, or without the credential and the tag of the run", len(sent))
			}
			if out := w.out.String(); strings.Contains(out, marker) || strings.Contains(out, runsKey) || strings.Contains(out, ofRun) {
				t.Error("a log line holds the task, the key or the credential")
			}

			// Whoever follows from the start, comes late, or reads page by page gets the same entries.
			_, page := read(t, base, me, "/runs/"+id+"/events")
			var all struct {
				Entries []map[string]any `json:"entries"`
				Next    any              `json:"next_after"`
			}
			must(t, json.Unmarshal(page, &all))
			if len(all.Entries) != len(live) || all.Next != nil || all.Entries[0]["kind"] != "start" {
				t.Fatalf("%d entries, and %d events", len(all.Entries), len(live))
			}
			late, _ := eventsOf(t, openStream(t, base, me, id, "1"))
			ended := 0
			for m, err := events.NextMsg(5 * time.Second); err == nil; m, err = events.NextMsg(100 * time.Millisecond) {
				if bytes.Contains(m.Data, []byte(id)) && m.Subject == "odin.sleipnir.run.ended" && bytes.Contains(m.Data, []byte(`"state":"done"`)) {
					ended++
				}
			}
			if ended != 1 {
				t.Errorf("%d events of the end", ended)
			}
			for m, err := told.NextMsg(time.Second); err == nil; m, err = told.NextMsg(100 * time.Millisecond) {
				if bytes.Contains(m.Data, []byte(id)) && bytes.Contains(m.Data, []byte("Done.")) {
					t.Error("a message holds the text of the model in clear")
				}
			}
			for i, e := range all.Entries {
				if e["seq"] != float64(i+1) || fmt.Sprint(e) != fmt.Sprint(live[i]) || i > 0 && fmt.Sprint(e) != fmt.Sprint(late[i-1]) {
					t.Errorf("entry %d is not the same everywhere", i+1)
				}
			}
			sum := all.Entries[0]["body"].(map[string]any)["system1"].(string)
			if status, text := read(t, base, me, "/runs/"+id+"/blobs/"+sum); status != http.StatusOK || len(text) == 0 {
				t.Errorf("the blob: %d", status)
			}
			if status, _ := read(t, base, me, "/runs/"+id+"/blobs/"+strings.Repeat("0", 64)); status != http.StatusNotFound {
				t.Errorf("a blob that is not there: %d", status)
			}
			other := w.issuer.Token(t, nil)
			for _, path := range []string{"/events", "/events/follow", "/blobs/" + sum} {
				if status, _ := read(t, base, other, "/runs/"+id+path); status != http.StatusNotFound {
					t.Errorf("%s of another user: %d", path, status)
				}
			}
		})

		// The run of a client calls with the key of the service, and nothing of it happens without its ceiling.
		side("the run of a client", func(t *testing.T) {
			nc := got(nats.Connect(w.stack.Var("ODIN_QUEUE_URL")))(t)
			t.Cleanup(nc.Close)
			ended := got(nc.SubscribeSync("odin.sleipnir.run.ended"))(t)
			must(t, nc.Flush())
			holds := func(step standin.Step) standin.Step { step.Ceiling = 25; return step }
			full := func(kind string) standin.Step {
				return standin.Step{Status: http.StatusTooManyRequests, Code: "ceiling_reached", Details: map[string]any{"subject_kind": kind}}
			}
			for name, c := range map[string]struct {
				cause, state string
				sent, asked  int // how often the tool ran, and how many calls of the model there were
				steps        []standin.Step
			}{
				"its ceiling holds":             {loop.CauseDone, "done", 1, 2, []standin.Step{holds(calls("send")), holds(says())}},
				"its ceiling is reached":        {loop.CauseCeiling, "stopped", 1, 2, []standin.Step{holds(calls("send")), full("run")}},
				"that of a team is reached":     {loop.CauseCeilingShared, "stopped", 1, 2, []standin.Step{holds(calls("send")), full("team")}},
				"nobody knows of its ceiling":   {loop.CauseNoCeiling, "failed", 0, 1, []standin.Step{calls("send")}},
				"its ceiling is dropped later":  {loop.CauseNoCeiling, "failed", 1, 2, []standin.Step{holds(calls("send")), calls("send")}},
				"its key may not set a ceiling": {loop.CauseNoCeiling, "failed", 0, 1, []standin.Step{{Status: http.StatusForbidden, Code: "forbidden", Details: map[string]any{"permission": "huginn.ceiling.run"}}}},
			} {
				s := w.scene(t, c.steps...)
				id, origin := s.createForClient(t)
				s.worker(t)
				s.until(t, 20*time.Second, name, func() bool { return got(s.table.GetOfClient(t.Context(), id))(t).State == runs.Ended })
				if r := got(s.table.GetOfClient(t.Context(), id))(t); r.Cause != c.cause || s.runs("send") != c.sent {
					t.Errorf("%s: it ends with %s after %d calls of the tool", name, r.Cause, s.runs("send"))
				}
				sent := s.model.Requests()
				if len(sent) != c.asked {
					t.Errorf("%s: %d calls of the model", name, len(sent))
				}
				for _, r := range sent {
					if h := r.Header; h.Get("Authorization") != "Bearer "+runsKey || h.Get("odin-run-ceiling") != "25" || h.Get("odin-tag-run") != id ||
						h.Get("odin-tag-client") != s.user || h.Get("odin-tag-hook") != "hok_1" {
						t.Errorf("%s: a call of the model without what belongs to it", name)
					}
				}
				if made, _ := w.heimdall.of(id); len(made) != 0 {
					t.Errorf("%s: Heimdall was asked for a credential", name)
				}
				told := 0
				for m, err := ended.NextMsg(10 * time.Second); err == nil; m, err = ended.NextMsg(300 * time.Millisecond) {
					var data map[string]any
					must(t, json.Unmarshal(m.Data, &data))
					if inner, ok := data["data"].(map[string]any); ok {
						data = inner
					}
					if data["run"] != id {
						continue
					}
					told++
					if data["owner_kind"] != "client" || data["owner_id"] != s.user || data["cause"] != c.cause || data["origin_id"] != origin || data["state"] != c.state {
						t.Errorf("%s: the event %v", name, data)
					}
				}
				if told != 1 {
					t.Errorf("%s: %d events of the end", name, told)
				}
				store := got(s.logs.Open(t.Context(), id, got(s.table.Key(t.Context(), id, s.user))(t)))(t)
				for _, e := range got(store.Read(t.Context(), 1))(t) {
					if line := string(got(json.Marshal(e))(t)); strings.Contains(line, runsKey) {
						t.Errorf("%s: an entry holds the key", name)
					}
				}
			}
			if out := w.out.String(); strings.Contains(out, marker) || strings.Contains(out, runsKey) {
				t.Error("a log line holds the task or the key")
			}
		})

		side("a run with a form", func(t *testing.T) {
			hands := func(args string) standin.Step {
				return answer("tool_calls", `{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"`+ids.New("call")+
					`","type":"function","function":{"name":"hand_in","arguments":`+strconv.Quote(args)+`}}]}`)
			}
			s := w.scene(t, hands(`{"sum":"3"}`), hands(`{"sum":3}`))
			id := s.createWith(t, loop.Create{Form: []byte(`{"type":"object","properties":{"sum":{"type":"integer"}},"required":["sum"]}`), OnlyForm: true})
			s.worker(t)
			s.becomes(t, id, runs.Ended, loop.CauseDone, 20*time.Second)
			r := s.row(t, id)
			store := got(s.logs.Open(t.Context(), id, got(s.table.Key(t.Context(), id, s.user))(t)))(t)
			if value := string(got(store.GetBlob(t.Context(), r.Value, 0, -1))(t)); r.Outcome != "form" || r.Tries != 2 || value != `{"sum":3}` {
				t.Errorf("it has handed in %s as %s at the try %d", value, r.Outcome, r.Tries)
			}
		})

		side("a killed worker", func(t *testing.T) {
			s := w.scene(t, calls("send"), says())
			id, free := s.create(t), s.hold(t)
			first := s.worker(t)
			s.until(t, 20*time.Second, "the call", func() bool { return s.runs("send") == 1 })
			s.worker(t)
			must(t, first.Kill())
			s.becomes(t, id, runs.Ended, loop.CauseDone, 60*time.Second)
			free()
			if s.runs("send") != 1 || fmt.Sprint(outcomes(s.entries(t, id))) != "[unknown]" {
				t.Errorf("sent %d times, %v", s.runs("send"), outcomes(s.entries(t, id)))
			}
		})

		side("two holders", func(t *testing.T) {
			s := w.scene(t, calls("send"), says())
			id, free := s.create(t), s.hold(t)
			s.worker(t)
			s.until(t, 20*time.Second, "the call", func() bool { return s.runs("send") == 1 })
			s.worker(t)
			lease := cache.Key("sleipnir", "lease", id)
			for s.row(t, id).State == runs.Running {
				must(t, s.stack.Cache().Del(t.Context(), lease)) // whoever is first takes it
				time.Sleep(200 * time.Millisecond)
				if t.Context().Err() != nil {
					return
				}
			}
			free()
			s.becomes(t, id, runs.Ended, loop.CauseDone, 30*time.Second)
			entries := s.entries(t, id)
			if s.runs("send") != 1 || len(outcomes(entries)) != 1 || entries[len(entries)-1].Body.Kind() != log.KindEnd {
				t.Errorf("sent %d times, %v", s.runs("send"), outcomes(entries))
			}
		})

		side("the queue is away", func(t *testing.T) {
			s := w.scene(t, says())
			at, queue := through(t, s.stack.Var("ODIN_QUEUE_URL"))
			s.worker(t, "ODIN_QUEUE_URL="+at)
			time.Sleep(3 * time.Second) // it runs and has nothing to do
			queue.set(true)
			id := s.create(t)
			s.until(t, 13*time.Second, "a start", func() bool { return s.row(t, id).State != runs.Queued })
			s.becomes(t, id, runs.Ended, loop.CauseDone, 20*time.Second)
		})

		side("the database is away", func(t *testing.T) {
			s := w.scene(t, calls("look"), calls("look", "send"), says())
			id, free := s.create(t), s.hold(t)
			at, db := through(t, s.stack.Var("ODIN_SLEIPNIR_DB_URL"))
			s.worker(t, "ODIN_SLEIPNIR_DB_URL="+at)
			s.until(t, 20*time.Second, "the call", func() bool { return s.runs("look") == 1 })
			db.set(true)
			free()
			s.until(t, 60*time.Second, "the end in the log", func() bool {
				e := s.entries(t, id)
				return e[len(e)-1].Body.Kind() == log.KindEnd
			})
			if s.runs("send") != 0 || fmt.Sprint(outcomes(s.entries(t, id))) != "[ok ok error]" {
				t.Errorf("sent %d times, %v", s.runs("send"), outcomes(s.entries(t, id)))
			}
			if r := s.row(t, id); r.State != runs.Running {
				t.Errorf("the row is %s", r.State)
			}
			db.set(false)
			s.becomes(t, id, runs.Ended, loop.CauseDone, 30*time.Second)
		})

		side("what a person sends", func(t *testing.T) {
			s := w.scene(t, calls("look"), calls("pay"), says(), calls("look"), calls("look"))
			base := w.service(t, API, append(slices.Clone(w.env), "ODIN_TENANT_ID="+s.tenant))
			me := w.issuer.Token(t, map[string]any{"sub": s.user, "tid": s.tenant})
			other := w.issuer.Token(t, map[string]any{"tid": s.tenant})
			id, free := s.create(t), s.hold(t)
			path := "/runs/" + id
			send := func(what, body string, want int, refusal string) map[string]any {
				t.Helper()
				status, a := ask(t, base, me, "POST", path+what, body)
				if status != want || refusal != "" && code(a) != refusal {
					t.Fatalf("%s: %d %v", what, status, a)
				}
				return a
			}
			s.worker(t)
			looked := func(n int) { s.until(t, 20*time.Second, "the call", func() bool { return s.runs("look") == n }) }

			looked(1)
			send("/messages", `{"text":"`+marker+`"}`, http.StatusAccepted, "")
			free()
			s.becomes(t, id, runs.Waiting, "", 20*time.Second)
			kinds := []log.Kind{}
			for _, e := range s.entries(t, id) {
				if k := e.Body.Kind(); k == log.KindUser || k == log.KindToolEnd || k == log.KindAsk {
					kinds = append(kinds, k)
				}
			}
			if want := []log.Kind{log.KindUser, log.KindToolEnd, log.KindUser, log.KindAsk}; !slices.Equal(kinds, want) {
				t.Errorf("the message does not stand behind the call: %v", kinds)
			}

			_, open := ask(t, base, me, "GET", path+"/asks", "")
			list := open["asks"].([]any)
			if len(list) != 1 || list[0].(map[string]any)["tool"] != "pay" {
				t.Fatalf("%v", open)
			}
			at := path + "/asks/" + list[0].(map[string]any)["ask"].(string) + "/answer"
			for _, one := range [][2]string{{"GET", path + "/asks"}, {"POST", at}, {"POST", path + "/messages"}, {"POST", path + "/stop"}, {"POST", path + "/interrupt"}} {
				body := map[string]string{at: `{"verdict":"yes"}`, path + "/messages": `{"text":"x"}`}[one[1]]
				if status, a := ask(t, base, other, one[0], one[1], body); status != http.StatusNotFound {
					t.Errorf("%v of another user: %d %v", one, status, a)
				}
			}
			var both sync.WaitGroup
			said := make([]int, 2)
			for i, verdict := range []string{"yes", "no"} {
				both.Go(func() { said[i], _ = ask(t, base, me, "POST", at, `{"verdict":"`+verdict+`"}`) })
			}
			both.Wait()
			s.becomes(t, id, runs.Ended, loop.CauseDone, 20*time.Second)
			// As a rule the second one is refused. If the run has taken the first one just before, the log ignores it.
			counted, paid := 0, 0
			for _, e := range s.entries(t, id) {
				if a, ok := e.Body.(*log.Answer); ok && !a.Ignored {
					if counted++; a.Verdict == log.VerdictYes {
						paid++
					}
				}
			}
			for _, status := range said {
				if status != http.StatusNoContent && status != http.StatusConflict {
					t.Errorf("an answer got %d", status)
				}
			}
			if counted != 1 || s.runs("pay") != paid {
				t.Errorf("%d answers count, and it paid %d times, not %d", counted, s.runs("pay"), paid)
			}
			send("/stop", "", http.StatusConflict, "run_ended")

			// A message opens the run again. A stop and an interrupt cut the call in flight.
			for i, signal := range []string{"/stop", "/interrupt"} {
				s.hold(t)
				send("/messages", `{"text":"Look again."}`, http.StatusAccepted, "")
				looked(2 + i)
				began := time.Now()
				send(signal, "", http.StatusNoContent, "")
				s.becomes(t, id, runs.Ended, loop.CausePerson, 10*time.Second)
				if d := time.Since(began); d > 5*time.Second {
					t.Errorf("%s took %v", signal, d)
				}
			}
			entries := s.entries(t, id)
			if open := loop.OpenAsks(entries); len(open) != 0 || len(outcomes(entries)) != 4 {
				t.Errorf("%v, and %d questions are open", outcomes(entries), len(open))
			}
		})

		// The run has sent, and waits for a yes to pay.
		paused := func(t *testing.T, more ...standin.Step) (s *scene, id string, putBack func()) {
			s = w.scene(t, append([]standin.Step{calls("send"), calls("pay")}, more...)...)
			id = s.create(t)
			putBack = s.copyOf(t, id)
			s.worker(t)
			s.becomes(t, id, runs.Waiting, "", 30*time.Second)
			return s, id, putBack
		}
		refused := func(t *testing.T, s *scene, id string) {
			t.Helper()
			s.exec(t, "UPDATE sleipnir_runs SET due_at = 0 WHERE id = ?", id)
			s.becomes(t, id, runs.Ended, loop.CauseOlderCopy, 30*time.Second)
			if s.runs("send") != 1 || s.runs("pay") != 0 {
				t.Errorf("sent %d times, paid %d times", s.runs("send"), s.runs("pay"))
			}
		}

		side("the object store is put back", func(t *testing.T) {
			s, id, putBack := paused(t)
			putBack()
			refused(t, s, id)
		})

		side("both stores are put back", func(t *testing.T) {
			s, id, putBack := paused(t, says())
			putBack()
			s.exec(t, "UPDATE sleipnir_runs SET unsafe_seq = 1 WHERE id = ?", id)
			cmd := exec.Command(w.program, "restored", "--before", "now")
			cmd.Env = s.env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			refused(t, s, id)
			s.becomes(t, s.create(t), runs.Ended, loop.CauseDone, 30*time.Second)
		})
	})
	t.Run("one run from its create to its end, and a user who is deleted", w.wholeWay)
}

// read gives an answer that may hold the text of a run.
func read(t *testing.T, base, token, path string) (int, []byte) {
	t.Helper()
	r := got(http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/sleipnir/v1"+path, nil))(t)
	r.Header.Set("Authorization", "Bearer "+token)
	a := got(http.DefaultClient.Do(r))(t)
	defer a.Body.Close()
	return a.StatusCode, got(io.ReadAll(a.Body))(t)
}

// openStream follows a run from behind the entry last.
func openStream(t *testing.T, base, token, id, last string) io.Reader {
	t.Helper()
	r := got(http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/sleipnir/v1/runs/"+id+"/events/follow", nil))(t)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Last-Event-ID", last)
	a := got(http.DefaultClient.Do(r))(t)
	t.Cleanup(func() { _ = a.Body.Close() })
	if a.StatusCode != http.StatusOK || a.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %s", a.StatusCode, a.Header.Get("Content-Type"))
	}
	return a.Body
}

// eventsOf reads the entries of a stream up to the end of the run, and the text that came before its entry.
func eventsOf(t *testing.T, stream io.Reader) (out []map[string]any, text string) {
	t.Helper()
	lines := bufio.NewScanner(stream)
	lines.Buffer(nil, 32<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok {
			continue
		}
		var e struct {
			Type, Text string
			Entry      map[string]any
		}
		must(t, json.Unmarshal([]byte(data), &e))
		if e.Type == "delta" {
			text += e.Text
			continue
		}
		if e.Entry["kind"] == "assistant" && text == "" {
			text = "nothing"
		}
		if out = append(out, e.Entry); e.Entry["kind"] == "end" {
			return out, text
		}
	}
	t.Fatalf("the stream ended after %d entries: %v", len(out), lines.Err())
	return nil, ""
}

// variable gives a variable of the scene.
func (s *scene) variable(name string) (v string) {
	for _, e := range s.env {
		if rest, ok := strings.CutPrefix(e, name+"="); ok {
			v = rest
		}
	}
	return v
}

// nobody is the door of whoever only makes a run.
type nobody struct{ door.Door }
