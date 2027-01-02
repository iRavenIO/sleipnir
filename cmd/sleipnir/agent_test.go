package main

import (
	"bytes"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/door/standin"
)

func (p *place) work(in string, more ...string) (code int, out, errs string) {
	p.t.Helper()
	var o, e bytes.Buffer
	code = command(p.t.Context(), p.args(append(more, "--input", "agent")...), streams{in: strings.NewReader(in), out: &o, errs: &e})
	return code, o.String(), e.String()
}

// What goes out has only the members that the contract knows, whatever the end was.
func TestTheWorkOfAnotherProgram(t *testing.T) {
	const nothing = `"tools":null,"profile":null,"ceiling":null,"place":null`
	bad := calls("hand_in", `{"sum":"three"}`)
	for name, c := range map[string]struct {
		steps []standin.Step
		form  string
		more  []string
		want  string
	}{
		"a text":       {[]standin.Step{says("It is done.")}, "null", nil, `{"result":"It is done."}`},
		"a form":       {[]standin.Step{calls("hand_in", `{"sum":3}`)}, sumForm, nil, `{"outcome":"form","result":{"sum":3}}`},
		"no form":      {[]standin.Step{calls("cannot", `{"reason":"None.","missing":[]}`)}, sumForm, nil, `{"outcome":"cannot","result":{"reason":"None.","missing":[]}}`},
		"a wrong form": {[]standin.Step{bad, bad, bad}, sumForm, nil, `{"failure":{"reason":"form_not_met"}}`},
		"a limit":      {[]standin.Step{writes("f")}, "null", []string{"--turns", "1"}, `{"failure":{"reason":"turns"}}`},
		"a refusal":    {[]standin.Step{stream("content_filter")}, "null", nil, `{"failure":{"reason":"model_refused"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t, c.steps...)
			p.allow("write")
			code, out, errs := p.work(`{"id":"0a","task":"Go.","form":`+c.form+`,`+nothing+`}`, c.more...)
			if code != exitDone || strings.Count(out, "\n") != 1 {
				t.Fatalf("%d, %s%s", code, out, errs)
			}
			var got, want map[string]any
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(c.want), &want); err != nil {
				t.Fatal(err)
			}
			if f, ok := got["failure"].(map[string]any); ok {
				if f["message"] == "" {
					t.Error("a failure without words")
				}
				delete(f, "message")
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %s, want %s", out, c.want)
			}
		})
	}
}

func TestWorkThatIsRefused(t *testing.T) {
	p := newPlace(t)
	for in, words := range map[string]string{
		`{"task":"Go.","ceiling":5}`:             "ceiling",
		`{"task":"Go.","tools":["read"]}`:        "tools",
		`{"task":"Go.","profile":"fast"}`:        "profile",
		`{"task":"Go.","place":{"read":["a"]}}`:  "place",
		`{"task":"Go.","hurry":true}`:            "hurry",
		`{"task":"Go.","form":{"type":"array"}}`: "form",
		`{"task":" "}`:                           "task",
		`Go.`:                                    "document",
		``:                                       "document",
	} {
		if code, out, errs := p.work(in); code != exitWrong || out != "" || !strings.Contains(errs, words) {
			t.Errorf("%s: %d, %s%s", in, code, out, errs)
		}
	}
	if code, _, errs := p.work(`{"task":"Go."}`, "--task", "Other."); code != exitWrong || !strings.Contains(errs, "come on the input") {
		t.Errorf("with a task by flag: %d, %s", code, errs)
	}
}
