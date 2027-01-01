//go:build integration

package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/iRavenIO/sleipnir/internal/cred"
)

// runsKey stands for the key of the service at Heimdall, and ofRun begins each credential that the stand-in makes.
const (
	runsKey = "Mimirsbrunnen0815"
	ofRun   = "Gjallarhorn4711"
)

// heimdall makes credentials as Heimdall does, and writes down what it was asked.
type heimdall struct {
	mu      sync.Mutex
	refuses string // the code of a refusal
	made    map[string][]string
	ended   map[string]int
}

func newHeimdall() *heimdall { return &heimdall{made: map[string][]string{}, ended: map[string]int{}} }

// of gives the subjects of the credentials that a run got, and how often it was ended.
func (h *heimdall) of(run string) ([]string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.made[run], h.ended[run]
}

func (h *heimdall) refuse(code string) { h.mu.Lock(); defer h.mu.Unlock(); h.refuses = code }

func (h *heimdall) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var in struct {
		Run     string `json:"run"`
		Subject string `json:"subject_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch {
	case r.Header.Get("Authorization") != "Bearer "+runsKey:
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"code":"invalid_token","message":"m"}}`)
	case h.refuses != "":
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"error":{"code":%q,"message":"m"}}`, h.refuses)
	case r.Method == http.MethodDelete:
		h.ended[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]++
		w.WriteHeader(http.StatusNoContent)
	default:
		h.made[in.Run] = append(h.made[in.Run], in.Subject)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"%s-%s","run":%q,"scopes":["huginn.call"],"expires_in":3600}`, ofRun, in.Run, in.Run)
	}
}

// before puts the stand-in before the server that has the keys of the tokens, and gives the address of both.
func (h *heimdall) before(t *testing.T, behind string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/", httputil.NewSingleHostReverseProxy(got(url.Parse(behind))(t)))
	h.on(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

func (h *heimdall) on(mux *http.ServeMux) {
	mux.Handle("/heimdall/v1/run-credentials", h)
	mux.Handle("/heimdall/v1/run-credentials/", h)
}

// The service gets a credential for each run with the token of its user, and keeps it sealed.
func (w *world) credentials(t *testing.T, me string) {
	body := `{"task":"` + marker + `"}`
	status, a := w.ask(t, me, "POST", "/runs", body)
	if status != http.StatusCreated {
		t.Fatalf("%d %v", status, a)
	}
	run := a["id"].(string)
	if made, _ := w.heimdall.of(run); len(made) != 1 || made[0] != me {
		t.Errorf("%d credentials, or not from the token of the user", len(made))
	}
	if rows := w.query(t, "SELECT credential, credential_ends FROM sleipnir_runs WHERE id = '"+run+"'"); strings.Contains(fmt.Sprint(rows), ofRun) ||
		rows[0][0] == "" || rows[0][1] == int64(0) {
		t.Errorf("the row holds %v", rows)
	}
	// Only a worker may open it.
	s := w.inside(t)
	if token, err := s.Creds.(*cred.Keeper).Pass(run).Token(t.Context()); err == nil || token != "" {
		t.Error("the service that answers requests can read a credential")
	}

	key := w.issuer.KeyWith(t, map[string]any{"user": w.userOf(t, run)}, "sleipnir.run.create", "sleipnir.run.control")
	if status, a := w.ask(t, key, "POST", "/runs", body); status != http.StatusForbidden {
		t.Errorf("a key that has no token of the user: %d %v", status, a)
	}
	w.heimdall.refuse("forbidden")
	if _, a := w.ask(t, me, "POST", "/runs", body); code(a) != "not_ready" {
		t.Errorf("the key of the service may do too little: %v", a)
	}
	if _, a := w.ask(t, w.issuer.AppToken(t, map[string]any{"sub": w.userOf(t, run)}, "sleipnir.run.create"), "POST", "/runs", body); code(a) != "forbidden" {
		t.Errorf("an application without the scope for a model: %v", a)
	}
	// The run has a good one, so a message does not fail.
	if status, a := w.ask(t, me, "POST", "/runs/"+run+"/messages", `{"text":"x"}`); status != http.StatusAccepted {
		t.Errorf("a message while Heimdall refuses: %d %v", status, a)
	}
	w.heimdall.refuse("")
	if status, a := w.ask(t, me, "POST", "/runs/"+run+"/messages", `{"text":"x"}`); status != http.StatusAccepted {
		t.Errorf("a message: %d %v", status, a)
	}
	if made, _ := w.heimdall.of(run); len(made) != 2 {
		t.Errorf("a message gave the run no new credential: %d", len(made))
	}
	if strings.Contains(w.out.String(), ofRun) || strings.Contains(w.out.String(), runsKey) {
		t.Error("a log line holds a credential")
	}
}

func (w *world) userOf(t *testing.T, run string) string {
	t.Helper()
	return fmt.Sprint(w.query(t, "SELECT owner_id FROM sleipnir_runs WHERE id = '"+run+"'")[0][0])
}
