package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/sleipnir/log"
)

func TestOwnerOf(t *testing.T) {
	key := func(user, client string, scopes ...string) credential.Caller {
		return credential.Caller{Kind: credential.Key, Key: "key_1", User: user, Client: client, Scopes: scopes}
	}
	for name, c := range map[string]struct {
		who  credential.Caller
		want owner
	}{
		"a person":                                 {credential.Caller{Kind: credential.User, User: "usr_1"}, owner{id: "usr_1"}},
		"an application":                           {credential.Caller{Kind: credential.User, User: "usr_1", App: true, Scopes: []string{"sleipnir.run.read"}}, owner{}},
		"the key of a client":                      {key("", "kcl_1", ScopeClient), owner{"kcl_1", true}},
		"a key without a client":                   {key("", "", ScopeClient), owner{}},
		"a client without the scope":               {key("", "kcl_1", "sleipnir.run.read"), owner{}},
		"a key that names a user":                  {key("usr_1", "kcl_1", "sleipnir.run.read"), owner{id: "usr_1"}},
		"the scope of clients, which names a user": {key("usr_1", "kcl_1", ScopeClient), owner{}},
		"nobody": {credential.Caller{Kind: credential.Key, Key: "key_1", Scopes: []string{"sleipnir.run.read"}}, owner{}},
	} {
		r := httptest.NewRequestWithContext(credential.With(t.Context(), c.who), http.MethodGet, "/sleipnir/v1/runs", nil)
		got, err := ownerOf(r, "read")
		if got != c.want || (c.want == owner{}) != errs.Is(err, "forbidden") {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}

func TestCreate_ForAClient(t *testing.T) {
	def := Defaults{Model: "m", Door: "openai_chat", Limits: log.Limits{Turns: 20, Minutes: 10, ModelCalls: 100}}
	who := credential.Caller{Kind: credential.Key, Key: "key_1", Client: "kcl_1", Scopes: []string{ScopeClient}}
	const limits = `"limits":{"turns":1,"minutes":1,"model_calls":1}`
	for field, rest := range map[string]string{
		"instructions":       `"model":"m","ceiling_credits":5,` + limits,
		"model":              `"instructions":"i","ceiling_credits":5,` + limits,
		"ceiling_credits":    `"instructions":"i","model":"m",` + limits,
		"limits.turns":       `"instructions":"i","model":"m","ceiling_credits":5`,
		"limits.minutes":     `"instructions":"i","model":"m","ceiling_credits":5,"limits":{"turns":1,"model_calls":1}`,
		"limits.model_calls": `"instructions":"i","model":"m","ceiling_credits":5,"limits":{"turns":1,"minutes":1}`,
	} {
		err := refused(t, def, who, `{"task":"x",`+rest+`}`)
		var e *errs.Error
		if !errs.Is(err, "invalid_request") || !errors.As(err, &e) || fmt.Sprint(e.Details["field"]) != field {
			t.Errorf("without %s: %v", field, err)
		}
	}
	for _, ceiling := range []string{"0", "-1", "1.5", `"5"`} {
		if err := refused(t, def, who, `{"task":"x","instructions":"i","model":"m","ceiling_credits":`+ceiling+`,`+limits+`}`); !errs.Is(err, "invalid_request") {
			t.Errorf("a ceiling of %s: %v", ceiling, err)
		}
	}
	for field, rest := range map[string]string{
		"present":   `"present":true`,
		"tags":      `"tags":{"run":"x"}`,
		"tags, two": `"tags":{"hook":"a\nb"}`,
	} {
		err := refused(t, def, who, `{"task":"x","instructions":"i","model":"m","ceiling_credits":5,`+limits+`,`+rest+`}`)
		if !errs.Is(err, "invalid_request") {
			t.Errorf("%s: %v", field, err)
		}
	}
	for _, document := range []string{"", "{", `{"agent":{"tool":{}}}`} {
		def.Policy = document
		if err := refused(t, def, who, `{"task":"x","instructions":"i","model":"m","ceiling_credits":5,`+limits+`}`); !errs.Is(err, "policy_required") {
			t.Errorf("with the policy %q: %v", document, err)
		}
	}
	person := credential.Caller{Kind: credential.User, User: "usr_1"}
	for field, rest := range map[string]string{"origin": `{"id":"fir_1"}`, "present": "false", "marked": "true", "tags": "{}"} {
		err := refused(t, def, person, `{"task":"x","`+field+`":`+rest+`}`)
		var e *errs.Error
		if !errors.As(err, &e) || fmt.Sprint(e.Details["field"]) != field {
			t.Errorf("a person with %s: %v", field, err)
		}
	}
}

func TestCreate_WithAForm(t *testing.T) {
	def := Defaults{Model: "m", Door: "openai_chat", Limits: log.Limits{Turns: 20, Minutes: 10, ModelCalls: 100}, Servers: map[string]string{"s": "https://s.test"}}
	person := credential.Caller{Kind: credential.User, User: "usr_1"}
	const form = `"form":{"type":"object"}`
	for name, c := range map[string]struct{ rest, field string }{
		"no schema":               {`"form":{"type":"strange"}`, "form"},
		"a schema at a distance":  {`"form":{"type":"object","$ref":"https://s.test/a.json"}`, "form"},
		"long facts":              {form + `,"facts":"` + strings.Repeat("x", maxFacts) + `"`, "facts"},
		"an input without a text": {`"inputs":[{"name":"event","text":""}]`, "inputs"},
		"only a form, and none":   {`"only_form":true`, "only_form"},
		"only a form, and a tool": {form + `,"only_form":true,"tools":["s"]`, "tools"},
	} {
		err := refused(t, def, person, `{"task":"x",`+c.rest+`}`)
		var e *errs.Error
		if !errors.As(err, &e) || fmt.Sprint(e.Details["field"]) != c.field {
			t.Errorf("%s: %v", name, err)
		}
	}
}
