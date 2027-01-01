package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
)

// A service without stores: a request that is not refused stops the test with a panic.
func refused(t *testing.T, def Defaults, who credential.Caller, body string) error {
	t.Helper()
	s := &Service{Defaults: func() Defaults { return def }}
	r := httptest.NewRequestWithContext(credential.With(t.Context(), who), http.MethodPost, "/sleipnir/v1/runs", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return s.create(httptest.NewRecorder(), r)
}

func TestCreate_Refuses(t *testing.T) {
	def := Defaults{Model: "m", Door: "anthropic_messages", Servers: map[string]string{"docs": "https://docs.test/mcp"},
		Limits: log.Limits{Turns: 20, Minutes: 10, ModelCalls: 100}}
	person := credential.Caller{Kind: credential.User, User: "usr_1"}
	for body, code := range map[string]string{
		`{"task":"x","policy":{}}`:   "policy_unsupported",
		`{"task":"x","policy":null}`: "policy_unsupported",
		`{"policy":{"allow":["*"]}}`: "policy_unsupported",
		`{}`:                         "invalid_request",
		`{"task":" "}`:               "invalid_request",
		`{"task":"x","modell":"y"}`:  "invalid_request",
		`{"task":"` + strings.Repeat("x", maxTask+1) + `"}`:                    "invalid_request",
		`{"task":"x","tools":["unknown"]}`:                                     "invalid_request",
		`{"task":"x","tools":["docs","docs"]}`:                                 "invalid_request",
		`{"task":"x","limits":{"turns":21}}`:                                   "invalid_request",
		`{"task":"x","limits":{"minutes":0}}`:                                  "invalid_request",
		`{"task":"x","limits":{"model_calls":-1}}`:                             "invalid_request",
		`{"task":"x","instructions":"` + strings.Repeat("x", maxTask+1) + `"}`: "invalid_request",
	} {
		if err := refused(t, def, person, body); !errs.Is(err, code) {
			t.Errorf("%.60s gave %v, not %s", body, err, code)
		}
	}
	if err := refused(t, Defaults{}, person, `{"task":"x"}`); !errs.Is(err, "not_ready") {
		t.Errorf("without a model: %v", err)
	}
	small := def
	small.Window = loop.MinWindow - 1
	if err := refused(t, small, person, `{"task":"x"}`); !errs.Is(err, "not_ready") {
		t.Errorf("with a window that no run can have: %v", err)
	}
	if err := refused(t, def, credential.Caller{Kind: credential.Key, Key: "key_1"}, `{"task":"x"}`); !errs.Is(err, "forbidden") {
		t.Errorf("a key that names nobody: %v", err)
	}
	for _, body := range []string{`{"task":"x","model":"m"}`, `{"task":"x","ceiling_credits":5}`} {
		if err := refused(t, def, person, body); !errs.Is(err, "invalid_request") {
			t.Errorf("a person's %s: %v", body, err)
		}
	}
}

func TestLimits_OnlyLower(t *testing.T) {
	most := log.Limits{Turns: 20, Minutes: 10, ModelCalls: 100}
	five := 5
	got, wrong := limits{Minutes: &five}.within(most)
	if wrong != "" || got != (log.Limits{Turns: 20, Minutes: 5, ModelCalls: 100}) {
		t.Errorf("got %v, %s", got, wrong)
	}
}
