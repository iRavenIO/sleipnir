//go:build integration

package app

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/iRavenIO/odin/pkg/ids"

	"github.com/iRavenIO/sleipnir/internal/runs"
)

// A run that belongs to the client of a key.
func TestClients(t *testing.T) {
	w := newWorld(t)
	w.migrate(t)
	w.base = w.service(t, API, w.env)
	client := ids.New("kcl")
	key := w.issuer.KeyWith(t, map[string]any{"client": client}, "sleipnir.run")
	other := w.issuer.KeyWith(t, map[string]any{"client": ids.New("kcl")}, "sleipnir.run")
	person, admin := w.issuer.Token(t, nil), w.issuer.Token(t, map[string]any{"role": "admin"})
	const rest = `"instructions":"` + marker + ` be brief","model":"another-model","limits":{"turns":3,"minutes":2,"model_calls":5}}`
	const body = `{"task":"` + marker + ` of a client","ceiling_credits":25,` + rest

	if status, a := w.ask(t, key, "POST", "/runs", `{"task":"x",`+rest); status != http.StatusBadRequest {
		t.Errorf("without a ceiling: %d %v", status, a)
	}
	if rows := w.query(t, "SELECT id FROM sleipnir_runs"); len(rows) != 0 {
		t.Errorf("a create that was refused left %v", rows)
	}
	make := func() string {
		t.Helper()
		status, made := w.ask(t, key, "POST", "/runs", body)
		if status != http.StatusCreated || made["owner_kind"] != "client" || made["owner_id"] != client || made["ceiling_credits"] != 25.0 {
			t.Fatalf("%d %v", status, made)
		}
		return made["id"].(string)
	}
	run := make()
	at := "/runs/" + run
	_, mine := w.ask(t, person, "POST", "/runs", `{"task":"x"}`)
	if mine["owner_kind"] != "user" || mine["ceiling_credits"] != nil {
		t.Errorf("a person's run: %v", mine)
	}

	for name, c := range map[string]struct {
		who, method, path, body string
		want                    int
	}{
		"its key reads the state":              {key, "GET", at, "", 200},
		"its key reads no events":              {key, "GET", at + "/events", "", 403},
		"its key follows nothing":              {key, "GET", at + "/events/follow", "", 403},
		"its key reads no text":                {key, "GET", at + "/blobs/" + "0000000000000000000000000000000000000000000000000000000000000000", "", 403},
		"its key sends no message":             {key, "POST", at + "/messages", `{"text":"x"}`, 403},
		"its key reads no questions":           {key, "GET", at + "/asks", "", 403},
		"its key deletes nothing":              {key, "DELETE", at, "", 403},
		"another client does not see it":       {other, "GET", at, "", 404},
		"another client does not stop it":      {other, "POST", at + "/stop", "", 404},
		"a key does not see a person's run":    {key, "GET", "/runs/" + mine["id"].(string), "", 404},
		"a person does not see it":             {person, "GET", at, "", 404},
		"a person does not read it":            {person, "GET", at + "/events", "", 404},
		"a person does not stop it":            {person, "POST", at + "/stop", "", 404},
		"a person does not delete it":          {person, "DELETE", at, "", 404},
		"a person does not list such runs":     {person, "GET", "/runs?owner_kind=client", "", 403},
		"an administrator reads it":            {admin, "GET", at, "", 200},
		"an administrator reads its events":    {admin, "GET", at + "/events", "", 200},
		"an administrator steers it not":       {admin, "POST", at + "/messages", `{"text":"x"}`, 404},
		"an administrator sees no one else's":  {admin, "GET", "/runs/" + mine["id"].(string), "", 404},
		"an administrator deletes no one else": {admin, "DELETE", "/runs/" + mine["id"].(string), "", 404},
	} {
		if status, a := w.ask(t, c.who, c.method, c.path, c.body); status != c.want {
			t.Errorf("%s: %d %v", name, status, a)
		}
	}

	for name, c := range map[string]struct {
		who, path string
		want      int
	}{"its key": {key, "/runs", 1}, "another client": {other, "/runs", 0}, "an administrator": {admin, "/runs?owner_kind=client", 1},
		"an administrator's own": {admin, "/runs", 0}} {
		if _, page := w.ask(t, c.who, "GET", c.path, ""); len(page["runs"].([]any)) != c.want {
			t.Errorf("the list of %s: %v", name, page)
		}
	}

	// The key reads what its run has handed in, and a message takes it away again.
	status, made := w.ask(t, key, "POST", "/runs", `{"task":"x","form":{"type":"object"},"facts":{"a":1},"only_form":true,"inputs":[{"name":"event","text":"`+marker+` of an event"}],"ceiling_credits":25,`+rest)
	if status != http.StatusCreated {
		t.Fatalf("with a form: %d %v", status, made)
	}
	formed, s := made["id"].(string), w.inside(t)
	if _, a := w.ask(t, key, "GET", "/runs/"+formed, ""); a["result"] != nil {
		t.Errorf("a run at work has the result %v", a["result"])
	}
	taken, ok, err := s.Table.Take(t.Context(), formed, "test")
	if must(t, err); !ok {
		t.Fatal("nobody can take the run")
	}
	store := got(s.Logs.Open(t.Context(), formed, got(s.Table.Key(t.Context(), formed, client))(t)))(t)
	value := got(store.PutBlob(t.Context(), []byte(`{"sum":3}`)))(t)
	got(s.Table.Settle(t.Context(), formed, "test", taken.Told, runs.Outcome{State: runs.Ended, Cause: "done", Handed: "form", Value: value, Tries: 2}))(t)
	if _, a := w.ask(t, key, "GET", "/runs/"+formed, ""); fmt.Sprint(a["result"]) != "map[form:map[sum:3] outcome:form tries:2]" {
		t.Errorf("the key reads the result %v", a["result"])
	} else if fmt.Sprint(a["read"]) != "map[level:stranger]" {
		t.Errorf("a run with the text of an event has read %v", a["read"])
	}
	must(t, s.Table.Tell(t.Context(), formed, false))
	if _, a := w.ask(t, key, "GET", "/runs/"+formed, ""); a["result"] != nil {
		t.Errorf("a run at work again has the result %v", a["result"])
	}
	if status, a := w.ask(t, admin, "DELETE", "/runs/"+formed, ""); status != http.StatusNoContent {
		t.Errorf("the run with a form: %d %v", status, a)
	}

	if status, a := w.ask(t, key, "POST", at+"/stop", ""); status != http.StatusNoContent {
		t.Errorf("its key stops it: %d %v", status, a)
	}
	second := "/runs/" + make()
	if status, a := w.ask(t, admin, "POST", second+"/stop", ""); status != http.StatusNoContent {
		t.Errorf("an administrator stops one: %d %v", status, a)
	}
	for _, path := range []string{at, second} {
		if status, a := w.ask(t, admin, "DELETE", path, ""); status != http.StatusNoContent {
			t.Errorf("an administrator deletes one: %d %v", status, a)
		}
		if status, _ := w.ask(t, key, "GET", path, ""); status != http.StatusNotFound {
			t.Errorf("a run that was deleted: %d", status)
		}
	}
	if left := w.stored(t, run); len(left) != 0 {
		t.Errorf("the object store holds %v", left)
	}
}
