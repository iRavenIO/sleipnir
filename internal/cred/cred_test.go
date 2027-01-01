package cred

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/door"
)

// world has a stand-in for Heimdall, and one sealed credential.
type world struct {
	*Keeper
	mu     sync.Mutex
	asked  []string // what was asked of Heimdall: the method, the path and the subject
	code   string   // of the refusal, or "away"
	sealed string
	ends   time.Time
}

func (w *world) Credential(context.Context, string) (string, time.Time, error) {
	return w.sealed, w.ends, nil
}

func (w *world) SetCredential(_ context.Context, _, sealed string, ends time.Time) error {
	if ends.After(w.ends) {
		w.sealed, w.ends = sealed, ends
	}
	return nil
}

func (w *world) Seal(_ context.Context, key string, plain []byte, aad string) (string, error) {
	return key + "|" + aad + "|" + string(plain), nil
}

func (w *world) Open(_ context.Context, key, sealed, aad string) ([]byte, error) {
	plain, ok := strings.CutPrefix(sealed, key+"|"+aad+"|")
	if !ok {
		return nil, errors.New("sealed for something else")
	}
	return []byte(plain), nil
}

func newWorld(t *testing.T) *world {
	w := &world{}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Run     string   `json:"run"`
			Subject string   `json:"subject_token"`
			Scopes  []string `json:"scopes"`
			Minutes int      `json:"minutes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		w.mu.Lock()
		defer w.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer the-key" {
			t.Errorf("the key is %q", r.Header.Get("Authorization"))
		}
		w.asked = append(w.asked, r.Method+" "+r.URL.Path+" "+in.Subject)
		switch {
		case w.code == "away":
			rw.WriteHeader(http.StatusBadGateway)
		case w.code == "no saga" && len(in.Scopes) == 1:
			rw.WriteHeader(http.StatusCreated)
			fmt.Fprint(rw, `{"token":"token-1","expires_in":3600}`)
		case w.code == "no saga":
			rw.WriteHeader(http.StatusForbidden)
			fmt.Fprint(rw, `{"error":{"code":"forbidden","message":"m"}}`)
		case w.code != "":
			rw.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(rw, `{"error":{"code":%q,"message":"m"}}`, w.code)
		case r.Method == http.MethodDelete:
			rw.WriteHeader(http.StatusNoContent)
		default:
			if in.Run != "run_1" || in.Minutes != 60 || fmt.Sprint(in.Scopes) != "[huginn.call saga.ingest]" {
				t.Errorf("asked %+v", in)
			}
			rw.WriteHeader(http.StatusCreated)
			fmt.Fprintf(rw, `{"token":"token-%d","expires_in":3600}`, len(w.asked))
		}
	}))
	t.Cleanup(server.Close)
	w.Keeper = &Keeper{Keys: w, Table: w, Tenant: "tnt_1", Heimdall: Heimdall{Base: server.URL, Key: func(context.Context) ([]byte, error) { return []byte("the-key"), nil }}}
	return w
}

// has gives the run a credential that ends after that time.
func (w *world) has(token string, left time.Duration) {
	w.sealed, _ = w.Seal(context.Background(), sealKey, []byte(token), w.place("run_1"))
	w.ends = time.Now().Add(left)
}

func TestPass(t *testing.T) {
	for name, c := range map[string]struct {
		left  time.Duration // 0: the run has no credential
		code  string
		token string
		err   error
		asked string
	}{
		"good for long":   {left: 40 * time.Minute, token: "old"},
		"renewed in time": {left: 10 * time.Minute, token: "token-1", asked: "POST /heimdall/v1/run-credentials old"},
		"renewed for the model alone": {left: 10 * time.Minute, code: "no saga", token: "token-1",
			asked: "POST /heimdall/v1/run-credentials old,POST /heimdall/v1/run-credentials old"},
		"refused, and good":         {left: 10 * time.Minute, code: "invalid_grant", token: "old", asked: "POST /heimdall/v1/run-credentials old"},
		"nobody answers, and good":  {left: 10 * time.Minute, code: "away", token: "old", asked: "POST /heimdall/v1/run-credentials old"},
		"ended":                     {left: -time.Second, err: ErrNone},
		"never had one":             {err: ErrNone},
		"nobody answers, and ended": {left: -time.Second, code: "away", err: ErrNone},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.code = c.code
			if c.left != 0 {
				w.has("old", c.left)
			}
			token, err := w.Pass("run_1").Token(t.Context())
			if token != c.token || !errors.Is(err, c.err) || strings.Join(w.asked, ",") != c.asked {
				t.Fatalf("%q, %v, asked %v", token, err, w.asked)
			}
			if c.token == "token-1" && (!strings.HasSuffix(w.sealed, "|token-1") || time.Until(w.ends) < 50*time.Minute) {
				t.Errorf("kept %q until %v", w.sealed, w.ends)
			}
		})
	}
}

// What the user or another worker has put there meanwhile is taken, and nothing is asked.
func TestPass_TakesTheNewerOne(t *testing.T) {
	w := newWorld(t)
	w.has("old", 10*time.Minute)
	p := w.Pass("run_1")
	p.held = Credential{Token: "old", Ends: w.ends}
	w.has("new", time.Hour)
	if token, err := p.Token(t.Context()); token != "new" || err != nil || len(w.asked) != 0 {
		t.Fatalf("%q, %v, asked %v", token, err, w.asked)
	}
}

// Many calls at once renew once.
func TestPass_RenewsOnce(t *testing.T) {
	w := newWorld(t)
	w.has("old", 10*time.Minute)
	p := w.Pass("run_1")
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			if token, err := p.Token(t.Context()); token != "token-1" || err != nil {
				t.Errorf("%q, %v", token, err)
			}
		})
	}
	all.Wait()
	if len(w.asked) != 1 {
		t.Errorf("asked %v", w.asked)
	}
}

type doorFunc func(door.Options) error

func (f doorFunc) Call(_ context.Context, _ *door.Request, opt door.Options, _ func(door.Event)) (*door.Answer, error) {
	return &door.Answer{}, f(opt)
}

func TestDoor(t *testing.T) {
	w := newWorld(t)
	w.has("old", time.Hour)
	var token string
	var sent []http.Header
	var fails error
	pass := w.Pass("run_1")
	pass.Now = func() (string, string) { return "the trace", "the span" }
	pass.Tags = map[string]string{"schedule": "sch_1"}
	d := pass.Door(func(with string) door.Door {
		token = with
		return doorFunc(func(opt door.Options) error { sent = append(sent, opt.Header); return fails })
	})
	given := http.Header{"X-Own": {"1"}}
	for range 2 {
		if _, err := d.Call(t.Context(), nil, door.Options{Header: given}, nil); err != nil {
			t.Fatal(err)
		}
	}
	h := sent[0]
	if token != "old" || h.Get("odin-tag-run") != "run_1" || h.Get("odin-session-id") != "run_1" || h.Get("odin-trace-id") != "the trace" ||
		h.Get("odin-parent-id") != "the span" || h.Get("X-Own") != "1" || h.Get("odin-tag-schedule") != "sch_1" || len(given) != 1 {
		t.Errorf("token %q, header %v, given %v", token, h, given)
	}
	if fmt.Sprint(sent[0]) != fmt.Sprint(sent[1]) {
		t.Errorf("two calls of a run: %v and %v", sent[0], sent[1])
	}
	fails = &door.Error{Status: http.StatusUnauthorized}
	if _, err := d.Call(t.Context(), nil, door.Options{}, nil); !errors.Is(err, ErrNone) {
		t.Errorf("a credential that was ended: %v", err)
	}
	fails = &door.Error{Status: http.StatusForbidden}
	if _, err := d.Call(t.Context(), nil, door.Options{}, nil); errors.Is(err, ErrNone) || err == nil {
		t.Errorf("another refusal: %v", err)
	}
}

func TestKeeper(t *testing.T) {
	w := newWorld(t)
	if living, err := w.Living(t.Context(), "run_1"); living || err != nil {
		t.Errorf("%v, %v", living, err)
	}
	if err := w.Begin(t.Context(), "run_1", "of-the-user"); err != nil || !strings.HasSuffix(w.sealed, "|token-1") {
		t.Errorf("%v, kept %q", err, w.sealed)
	}
	if living, err := w.Living(t.Context(), "run_1"); !living || err != nil {
		t.Errorf("%v, %v", living, err)
	}
	if err := w.End(t.Context(), "run_1"); err != nil || w.asked[1] != "DELETE /heimdall/v1/run-credentials/run_1 " {
		t.Errorf("%v, asked %v", err, w.asked)
	}
	w.code = "forbidden"
	var refused *Refused
	if err := w.Begin(t.Context(), "run_1", "of-the-user"); !errors.As(err, &refused) || refused.Code != "forbidden" {
		t.Errorf("%v", err)
	}
	w.code = "away"
	if err := w.Begin(t.Context(), "run_1", "of-the-user"); !errors.Is(err, ErrAway) {
		t.Errorf("%v", err)
	}
	w.Heimdall.Base = "http://127.0.0.1:1"
	if err := w.Begin(t.Context(), "run_1", "of-the-user"); !errors.Is(err, ErrAway) {
		t.Errorf("%v", err)
	}
	w.Heimdall.Key = func(context.Context) ([]byte, error) { return nil, nil }
	if err := w.Begin(t.Context(), "run_1", "of-the-user"); !errors.Is(err, ErrNoKey) {
		t.Errorf("%v", err)
	}
}

// A run of a client has no user. It calls with the key of the service, and nobody asks Heimdall for a credential.
func TestPass_OfAClient(t *testing.T) {
	var key []byte
	keeper := &Keeper{Heimdall: Heimdall{Base: "http://127.0.0.1:1", Key: func(context.Context) ([]byte, error) { return slices.Clone(key), nil }}}
	pass := keeper.Pass("run_1")
	pass.Client, pass.Ceiling, pass.Tags = "kcl_1", 25, map[string]string{"schedule": "sch_1"}
	var token string
	var sent door.Options
	d := pass.Door(func(with string) door.Door {
		token = with
		return doorFunc(func(opt door.Options) error { sent = opt; return nil })
	})
	if _, err := d.Call(t.Context(), nil, door.Options{}, nil); !errors.Is(err, ErrNone) || sent.Header != nil {
		t.Errorf("without a key: %v", err)
	}
	if err := keeper.Ready(t.Context()); !errors.Is(err, ErrNoKey) {
		t.Errorf("without a key: %v", err)
	}
	key = []byte("the key of the service")
	if _, err := d.Call(t.Context(), nil, door.Options{}, nil); err != nil {
		t.Fatal(err)
	}
	if h := sent.Header; token != string(key) || sent.Ceiling != 25 || h.Get("odin-tag-run") != "run_1" || h.Get("odin-tag-client") != "kcl_1" ||
		h.Get("odin-tag-schedule") != "sch_1" {
		t.Errorf("token %q, options %+v", token, sent)
	}
	if err := keeper.Ready(t.Context()); err != nil {
		t.Error(err)
	}
	sent, pass.Ceiling = door.Options{}, 0
	if _, err := d.Call(t.Context(), nil, door.Options{}, nil); !errors.Is(err, door.ErrNoCeiling) || sent.Header != nil {
		t.Errorf("without a ceiling: %v", err)
	}
}
