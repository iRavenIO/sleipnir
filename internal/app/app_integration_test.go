//go:build integration

// The tests that need tables are all in this package and run one after the other, because the names of the tables are
// fixed. They stop where the stack holds tables of Sleipnir already, so nothing that was there before is changed.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"

	"github.com/iRavenIO/sleipnir/internal/api"
	"github.com/iRavenIO/sleipnir/internal/cred"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/log/objstore"
	"github.com/iRavenIO/sleipnir/tool/mcp/standin"
)

// marker stands in every text that only the log of a run may hold.
const marker = "Ygdrasilswurzel4711"

// must stops the test at an error.
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func got[T any](v T, err error) func(t *testing.T) T {
	return func(t *testing.T) T { t.Helper(); must(t, err); return v }
}

// world is the development stack with the program on it.
type world struct {
	stack    *testkit.Env
	db       *rq.DB
	issuer   *testkit.Issuer // stands for Heimdall, with the next
	heimdall *heimdall
	objects  *blob.Store
	program  string
	hands    *standin.Server // an MCP server, and its address
	toolsAt  string
	env      []string
	base     string
	out      *output
}

// output is what the program writes.
type output struct {
	mu  sync.Mutex
	all bytes.Buffer
}

func (o *output) Write(b []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.all.Write(b)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.all.String()
}

func (w *world) query(t *testing.T, sql string) (out [][]any) {
	t.Helper()
	rows := got(w.db.Query(context.Background(), rq.Strong, rq.Stmt{SQL: sql}))(t)
	for rows.Next() {
		line := make([]any, len(rows.Columns()))
		to := make([]any, len(line))
		for i := range line {
			to[i] = &line[i]
		}
		must(t, rows.Scan(to...))
		out = append(out, line)
	}
	return out
}

const tables = `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'sleipnir\_%' ESCAPE '\' ORDER BY name`

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	w := &world{stack: testkit.Stack(t), out: &output{}, heimdall: newHeimdall()}
	w.db = got(rq.Open(w.stack.Var("ODIN_SLEIPNIR_DB_URL")))(t)
	if found := w.query(t, tables); len(found) != 0 {
		t.Skipf("NOT RUN: the stack already holds %d tables of Sleipnir", len(found))
	}
	t.Cleanup(func() {
		for _, row := range w.query(t, tables) {
			got(w.db.Exec(ctx, rq.Stmt{SQL: fmt.Sprintf("DROP TABLE %v", row[0])}))(t)
		}
	})
	entries := w.stack.Cache()
	w.issuer = testkit.NewIssuer(t, entries, clock.System{})
	w.issuer.Base = w.heimdall.before(t, w.issuer.Base)
	w.objects = w.open(t, w.issuer.Tenant)
	w.hands, w.toolsAt = newHands(t)

	entry := func(key string, v any) {
		was, found, err := entries.Get(ctx, key)
		must(t, err)
		t.Cleanup(func() {
			if found {
				must(t, entries.Set(ctx, key, was, 0))
			} else {
				must(t, entries.Del(ctx, key))
			}
		})
		must(t, entries.Set(ctx, key, string(got(json.Marshal(v))(t)), 0))
	}
	entry(cache.Key("odin", "install"), map[string]any{"v": 1, "state": "installed", "version": "0.0.0", "upgrading_to": "", "tenant": w.issuer.Tenant})
	entry(cache.Key("odin", "settings", "sleipnir"), map[string]any{"v": 1, "values": w.values(t)})

	w.program = filepath.Join(t.TempDir(), "sleipnir")
	// With the race detector: a program that touches one thing from two sides at once fails here, and not some day.
	if out, err := exec.Command("go", "build", "-race", "-o", w.program, "../../cmd/sleipnir").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	w.env = append(os.Environ(), "ODIN_NAME="+w.stack.Name().String(), "ODIN_TENANT_ID="+w.issuer.Tenant, "ODIN_BASE_URL="+w.issuer.Base,
		"ODIN_KEYSERVICE_TOKEN_FILE="+w.tokenFile(API))
	for _, name := range []string{"ODIN_SLEIPNIR_DB_URL", "ODIN_CACHE_URL", "ODIN_QUEUE_URL", "ODIN_KEYSERVICE_URL"} {
		w.env = append(w.env, name+"="+w.stack.Var(name))
	}
	return w
}

// open gives the objects of a tenant.
func (w *world) open(t *testing.T, tenant string) *blob.Store {
	t.Helper()
	return got(blob.Open(blob.Config{Endpoint: w.stack.Var("DEV_OBJECT_STORE_ENDPOINT"), Region: w.stack.Var("DEV_OBJECT_STORE_REGION"),
		Bucket: w.stack.Var("DEV_OBJECT_STORE_BUCKET"), AccessKey: w.stack.Var("DEV_OBJECT_STORE_ACCESS_KEY"),
		SecretKey: w.stack.Var("DEV_OBJECT_STORE_SECRET_KEY"), Tenant: tenant, Product: product}))(t)
}

// tokenFile has the rights of that service, and no more.
func (w *world) tokenFile(service string) string {
	return filepath.Join(filepath.Dir(w.stack.KeyServiceTokenFile()), "sleipnir-"+service+".token")
}

// values stand in for Odin's config service.
func (w *world) values(t *testing.T) map[string]any {
	t.Helper()
	value := func(v any) map[string]any { return map[string]any{"value": v, "version": 1} }
	out := map[string]any{objectStore + "path_style": value(true), "sleipnir.model.name": value("a-model"), "sleipnir.model.door": value("openai_chat"),
		"sleipnir.tools.servers": value(map[string]string{"closed": "http://127.0.0.1:1/mcp", "hands": w.toolsAt}), "sleipnir.limits.turns": value(20),
		"sleipnir.origin.clients": value(map[string]string{scheduler: "dagr", hooks: "hooks"}),
		"sleipnir.policy.default": value(rules)}
	for name, from := range map[string]string{"endpoint": "ENDPOINT", "region": "REGION", "bucket": "BUCKET", "access_key": "ACCESS_KEY"} {
		out[objectStore+name] = value(w.stack.Var("DEV_OBJECT_STORE_" + from))
	}
	root := got(sealer.OpenWithTokenFile(w.stack.Var("ODIN_KEYSERVICE_URL"), w.stack.KeyServiceTokenFile(), w.stack.Name()))(t)
	for name, secret := range map[string]string{objectStore + "secret_key": w.stack.Var("DEV_OBJECT_STORE_SECRET_KEY"), "sleipnir.runs.key": runsKey} {
		sealed := got(root.Seal(context.Background(), "odin-sleipnir-settings", []byte(secret), "settings/"+name))(t)
		out[name] = value(map[string]string{"sealed": sealed})
	}
	return out
}

func (w *world) migrate(t *testing.T) string {
	t.Helper()
	cmd := exec.Command(w.program, "migrate")
	cmd.Env = w.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

// service runs a part of the service until the test ends, waits until it is ready and gives its address.
func (w *world) service(t *testing.T, name string, env []string) string {
	t.Helper()
	free := func() string {
		l := got(net.Listen("tcp", "127.0.0.1:0"))(t)
		defer l.Close()
		return l.Addr().String()
	}
	public, internal := free(), free()
	cmd := exec.Command(w.program, name)
	cmd.Env = append(slices.Clone(env), "ODIN_HTTP_ADDR="+public, "ODIN_INTERNAL_ADDR="+internal)
	cmd.Stdout, cmd.Stderr = w.out, w.out
	must(t, cmd.Start())
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-ended:
			if err != nil {
				t.Errorf("the service ended with %v: %s", err, w.out)
			}
		case <-time.After(40 * time.Second):
			_ = cmd.Process.Kill()
			t.Error("the service does not end")
		}
	})
	for until := time.Now().Add(40 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		a, err := http.Get("http://" + internal + "/readyz")
		if err == nil {
			_ = a.Body.Close()
			if a.StatusCode == http.StatusOK {
				return "http://" + public
			}
		}
		if time.Now().After(until) {
			t.Fatalf("the service is not ready: %s", w.out)
		}
	}
}

func (w *world) ask(t *testing.T, token, method, path, body string, header ...string) (int, map[string]any) {
	t.Helper()
	return ask(t, w.base, token, method, path, body, header...)
}

// ask sends a request and gives the status and the answer.
func ask(t *testing.T, base, token, method, path, body string, header ...string) (int, map[string]any) {
	t.Helper()
	r := got(http.NewRequestWithContext(t.Context(), method, base+"/sleipnir/v1"+path, strings.NewReader(body)))(t)
	r.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	a := got(http.DefaultClient.Do(r))(t)
	defer a.Body.Close()
	data := got(io.ReadAll(a.Body))(t)
	if bytes.Contains(data, []byte(marker)) {
		t.Errorf("%s %s answers with the text of a run", method, path)
	}
	out := map[string]any{}
	if len(data) > 0 {
		must(t, json.Unmarshal(data, &out))
	}
	return a.StatusCode, out
}

func code(answer map[string]any) any {
	e, _ := answer["error"].(map[string]any)
	return e["code"]
}

// stored gives the names of the objects of a run.
func (w *world) stored(t *testing.T, run string) (out []string) {
	t.Helper()
	for after := ""; ; {
		page := got(w.objects.List(context.Background(), run+"/", after))(t)
		if len(page) == 0 {
			return out
		}
		for _, o := range page {
			out, after = append(out, o.Key), o.Key
		}
	}
}

// inside is the service without its program, on the same stores.
func (w *world) inside(t *testing.T) *api.Service {
	t.Helper()
	keys := got(sealer.OpenWithTokenFile(w.stack.Var("ODIN_KEYSERVICE_URL"), w.tokenFile(API), w.stack.Name()))(t)
	table := &runs.Table{DB: w.db, Tenant: w.issuer.Tenant, Clock: clock.System{}}
	return &api.Service{
		Table: table,
		Creds: w.keeper(table, keys, w.issuer.Base),
		Logs:  &runs.Logs{Objects: func(context.Context) (objstore.Objects, error) { return w.objects, nil }, Keys: keys, Tenant: w.issuer.Tenant},
		Keys:  got(once.Open(w.db, "sleipnir_", clock.System{}))(t),
	}
}

func (w *world) keeper(table *runs.Table, keys *sealer.Sealer, base string) *cred.Keeper {
	return &cred.Keeper{Keys: keys, Table: table, Tenant: table.Tenant,
		Heimdall: cred.Heimdall{Base: base, Key: func(context.Context) ([]byte, error) { return []byte(runsKey), nil }}}
}

func TestService(t *testing.T) {
	w := newWorld(t)
	w.migrate(t)
	before := w.query(t, "SELECT number FROM sleipnir_schema_migration")
	w.migrate(t)
	if after := w.query(t, "SELECT number FROM sleipnir_schema_migration"); len(after) != len(before) || len(after) == 0 {
		t.Errorf("a second migrate: %v, then %v", before, after)
	}
	w.base = w.service(t, API, w.env)
	nc := got(nats.Connect(w.stack.Var("ODIN_QUEUE_URL")))(t)
	t.Cleanup(nc.Close)
	var heard sync.Map
	got(nc.Subscribe("odin.>", func(m *nats.Msg) { heard.Store(m.Subject+" "+string(m.Data), true) }))(t)
	must(t, nc.Flush())
	t.Cleanup(func() { w.forgetWakes(t, nc) })

	usr := ids.New("usr")
	me, other := w.issuer.Token(t, map[string]any{"sub": usr}), w.issuer.Token(t, nil)
	body := `{"task":"` + marker + ` first","instructions":"` + marker + ` be brief","limits":{"turns":3}}`
	var run string

	t.Run("create, read and list", func(t *testing.T) {
		status, made := w.ask(t, me, "POST", "/runs", body)
		if status != http.StatusCreated || made["state"] != "queued" {
			t.Fatalf("%d %v", status, made)
		}
		run = made["id"].(string)
		if status, one := w.ask(t, me, "GET", "/runs/"+run, ""); status != http.StatusOK || one["id"] != run || one["cause"] != nil {
			t.Errorf("%d %v", status, one)
		}
		_, second := w.ask(t, me, "POST", "/runs", body)
		_, page := w.ask(t, me, "GET", "/runs?limit=1", "")
		first := page["runs"].([]any)
		if len(first) != 1 || first[0].(map[string]any)["id"] != second["id"] || page["next_cursor"] == nil {
			t.Fatalf("the newest stands first: %v", page)
		}
		_, page = w.ask(t, me, "GET", "/runs?limit=1&cursor="+page["next_cursor"].(string), "")
		if last := page["runs"].([]any); len(last) != 1 || last[0].(map[string]any)["id"] != run || page["next_cursor"] != nil {
			t.Errorf("the second page: %v", page)
		}
	})

	t.Run("the log begins with the run and its task", func(t *testing.T) {
		s := w.inside(t)
		store := got(s.Logs.Open(t.Context(), run, got(s.Table.Key(t.Context(), run, usr))(t)))(t)
		entries := got(store.Read(t.Context(), 1))(t)
		if len(entries) != 1 {
			t.Fatalf("%d entries", len(entries))
		}
		start := entries[0].Body.(*log.Start)
		if start.Limits != (log.Limits{Turns: 3, Minutes: 30, ModelCalls: 300}) || start.Model != "a-model" || !start.Person {
			t.Errorf("%+v", start)
		}
		if text := got(store.GetBlob(t.Context(), start.System2[0], 0, -1))(t); string(text) != marker+" be brief" {
			t.Errorf("the instructions: %s", text)
		}
		items := got(store.Items(t.Context()))(t)
		if len(items) != 1 || !bytes.Contains(items[0].Data, []byte(marker+" first")) {
			t.Errorf("the task waits %d times", len(items))
		}
	})

	t.Run("another user", func(t *testing.T) {
		for _, method := range []string{"GET", "DELETE"} {
			if status, a := w.ask(t, other, method, "/runs/"+run, ""); status != http.StatusNotFound {
				t.Errorf("%s: %d %v", method, status, a)
			}
		}
		if _, page := w.ask(t, other, "GET", "/runs", ""); len(page["runs"].([]any)) != 0 {
			t.Errorf("%v", page)
		}
		if status, a := w.ask(t, w.issuer.AppToken(t, map[string]any{"sub": usr}, "sleipnir.run.read"), "GET", "/runs/"+run, ""); status != http.StatusForbidden {
			t.Errorf("another application: %d %v", status, a)
		}
		if status, a := w.ask(t, me, "GET", "/runs/x", ""); status != http.StatusNotFound {
			t.Errorf("%d %v", status, a)
		}
	})

	t.Run("one key is one run", func(t *testing.T) {
		key := []string{"Idempotency-Key", ids.New("key")}
		count := func() int { return len(w.query(t, "SELECT id FROM sleipnir_runs")) }
		had := count()
		_, first := w.ask(t, me, "POST", "/runs", body, key...)
		_, again := w.ask(t, me, "POST", "/runs", body, key...)
		if first["id"] == nil || first["id"] != again["id"] || count() != had+1 {
			t.Errorf("%v and %v, %d rows more", first, again, count()-had)
		}
		if status, a := w.ask(t, me, "POST", "/runs", `{"task":"another"}`, key...); status != http.StatusConflict {
			t.Errorf("%d %v", status, a)
		}
	})

	t.Run("the credential of a run", func(t *testing.T) { w.credentials(t, me) })

	t.Run("what is refused", func(t *testing.T) {
		had := len(w.query(t, "SELECT id FROM sleipnir_runs WHERE phase = 'open'"))
		for body, want := range map[string]string{
			`{"task":"` + marker + `","policy":{}}`:                "policy_unsupported",
			`{"task":"` + marker + `","limits":{"turns":21}}`:      "invalid_request",
			`{"task":"` + marker + `","tools":["` + marker + `"]}`: "invalid_request",
			// The address of this server lies in the service's own network.
			`{"task":"` + marker + `","tools":["closed"]}`: "tools_unavailable",
		} {
			if _, a := w.ask(t, me, "POST", "/runs", body); code(a) != want {
				t.Errorf("%s gave %v", body, a)
			}
		}
		if now := len(w.query(t, "SELECT id FROM sleipnir_runs WHERE phase = 'open'")); now != had {
			t.Errorf("%d runs more", now-had)
		}
	})

	t.Run("the text is in no column, line or message", func(t *testing.T) {
		for _, table := range w.query(t, tables) {
			rows := w.query(t, fmt.Sprintf("SELECT * FROM %v", table[0]))
			if strings.Contains(fmt.Sprint(rows), marker) {
				t.Errorf("%v holds it", table[0])
			}
		}
		if strings.Contains(w.out.String(), marker) {
			t.Error("a log line holds it")
		}
		must(t, nc.Flush())
		wakes := 0
		heard.Range(func(m, _ any) bool {
			if strings.Contains(m.(string), marker) {
				t.Errorf("a message holds it: %s", m)
			}
			if strings.HasPrefix(m.(string), api.Wake+" ") && strings.Contains(m.(string), run) {
				wakes++
			}
			return true
		})
		if wakes != 1 {
			t.Errorf("%d messages wake the workers for the run", wakes)
		}
		for _, name := range w.stored(t, run) {
			r := got(w.objects.Get(t.Context(), name))(t)
			if data := got(io.ReadAll(r))(t); bytes.Contains(data, []byte(marker)) {
				t.Errorf("the object %s is not sealed", name)
			}
			_ = r.Close()
		}
	})

	t.Run("delete", func(t *testing.T) {
		if len(w.stored(t, run)) == 0 {
			t.Fatal("the run has no objects")
		}
		got(w.db.Exec(t.Context(), rq.Stmt{SQL: "UPDATE sleipnir_runs SET state = 'running' WHERE id = ?", Args: []any{run}}))(t)
		if status, a := w.ask(t, me, "DELETE", "/runs/"+run, ""); status != http.StatusConflict || code(a) != "run_active" {
			t.Errorf("a run at work: %d %v", status, a)
		}
		got(w.db.Exec(t.Context(), rq.Stmt{SQL: "UPDATE sleipnir_runs SET state = 'ended' WHERE id = ?", Args: []any{run}}))(t)
		if status, a := w.ask(t, me, "DELETE", "/runs/"+run, ""); status != http.StatusNoContent {
			t.Fatalf("%d %v", status, a)
		}
		if left := w.stored(t, run); len(left) != 0 {
			t.Errorf("%v is left", left)
		}
		if rows := w.query(t, "SELECT id FROM sleipnir_runs WHERE id = '"+run+"'"); len(rows) != 0 {
			t.Error("the row is left")
		}
		if _, ended := w.heimdall.of(run); ended != 1 {
			t.Errorf("its credential was ended %d times", ended)
		}
		if status, _ := w.ask(t, me, "GET", "/runs/"+run, ""); status != http.StatusNotFound {
			t.Errorf("%d", status)
		}
	})

	t.Run("what broke off is finished", func(t *testing.T) {
		s, ctx := w.inside(t), t.Context()
		leave := func(phase string, age time.Duration) string {
			id := log.NewRunID()
			must(t, s.Table.Make(ctx, id, usr, got(s.Logs.NewKey(ctx, id))(t)))
			must(t, w.objects.Put(ctx, id+"/runs/"+id+"/blobs/x", strings.NewReader("x"), 1))
			got(w.db.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET phase = ?, created_at = ? WHERE id = ?",
				Args: []any{phase, time.Now().Add(-age).UnixMilli(), id}}))(t)
			return id
		}
		old, young, removed := leave("being_made", 2*time.Hour), leave("being_made", time.Minute), leave("being_removed", 0)
		if status, _ := w.ask(t, me, "GET", "/runs/"+young, ""); status != http.StatusNotFound {
			t.Errorf("a run that is not made yet is shown: %d", status)
		}
		must(t, s.Sweep(ctx))
		for id, stays := range map[string]bool{old: false, young: true, removed: false} {
			if there := len(w.stored(t, id)) > 0; there != stays {
				t.Errorf("objects: %v, not %v", there, stays)
			}
			if there := len(w.query(t, "SELECT id FROM sleipnir_runs WHERE id = '"+id+"'")) > 0; there != stays {
				t.Errorf("row: %v, not %v", there, stays)
			}
		}
		if err := s.Table.Open(ctx, old); err == nil {
			t.Error("a create that was given up goes on")
		}
		if err := s.Table.BeginRemoval(ctx, young, usr); err == nil || errors.Is(err, runs.ErrActive) {
			t.Errorf("a run that is not made yet: %v", err)
		}
	})
}

// forgetWakes takes the messages of this test out of the stream.
func (w *world) forgetWakes(t *testing.T, nc *nats.Conn) {
	t.Helper()
	ctx := context.Background()
	stream := got(got(jetstream.New(nc))(t).Stream(ctx, "SLEIPNIR"))(t)
	must(t, stream.Purge(ctx))
}
