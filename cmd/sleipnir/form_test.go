package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/log"
)

const sumForm = `{"type":"object","properties":{"sum":{"type":"integer"}},"required":["sum"],"additionalProperties":false}`

func (p *place) file(name, text string) string {
	p.t.Helper()
	path := filepath.Join(filepath.Dir(p.root), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		p.t.Fatal(err)
	}
	return path
}

func TestTheFormOfARun(t *testing.T) {
	p := newPlace(t, calls("hand_in", `{"sum":"three"}`), calls("hand_in", `{"sum":3}`))
	form, facts := p.file("form.json", sumForm), p.file("facts.json", `{"a":1}`)
	v := p.run(exitDone, "done", "--task", "Go.", "--form", form, "--facts", facts)
	if v.Outcome != "form" || string(v.Form) != `{"sum":3}` || v.Cannot != nil {
		t.Errorf("got %+v", v)
	}
	if start := p.entries(v.Run)[0].Body.(*log.Start); start.Form == "" || start.Facts == "" {
		t.Errorf("the first entry is %+v", start)
	}
	// A later start prints the same, and refuses another form.
	for _, more := range [][]string{nil, {"--form", form, "--facts", facts}} {
		if v := p.run(exitDone, "done", append(more, "--run", v.Run)...); string(v.Form) != `{"sum":3}` {
			t.Errorf("%v: got %+v", more, v)
		}
	}
	for name, more := range map[string][]string{
		"another form":  {"--form", p.file("other.json", sumForm+" ")},
		"another facts": {"--facts", p.file("other-facts.json", `{"a":2}`)},
	} {
		var out, errs bytes.Buffer
		if code := command(t.Context(), p.args(append(more, "--run", v.Run)...), streams{out: &out, errs: &errs}); code != exitWrong || out.Len() > 0 ||
			!strings.Contains(errs.String(), "has begun with another") {
			t.Errorf("%s: %d, %s%s", name, code, &out, &errs)
		}
	}
}

func TestARunWithoutAValue(t *testing.T) {
	p := newPlace(t, calls("cannot", `{"reason":"There is no list.","missing":["the list"]}`))
	form := p.file("form.json", sumForm)
	if v := p.run(exitDone, "done", "--task", "Go.", "--form", form); v.Outcome != "cannot" || v.Form != nil || !strings.Contains(string(v.Cannot), "There is no list.") {
		t.Errorf("got %+v", v)
	}
	bad := calls("hand_in", `{"sum":"three"}`)
	p = newPlace(t, bad, bad, bad)
	if v := p.run(exitFailed, "form_not_met", "--task", "Go.", "--form", p.file("form.json", sumForm)); v.Outcome != "" || v.Form != nil {
		t.Errorf("got %+v", v)
	}
	p = newPlace(t, bad)
	if v := p.run(exitLimit, "turns", "--task", "Go.", "--turns", "1", "--form", p.file("form.json", sumForm)); v.Outcome != "" || v.Form != nil {
		t.Errorf("got %+v", v)
	}
}

// The program died after the model had handed in and before the end stood in the log.
func TestACrashBeforeTheEndOfAForm(t *testing.T) {
	p := newPlace(t, calls("hand_in", `{"sum":3}`)) // a second call of the model would fail
	v := p.run(exitDone, "done", "--task", "Go.", "--form", p.file("form.json", sumForm))
	n := len(p.entries(v.Run))
	path := filepath.Join(p.logs, v.Run+".jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != n {
		t.Fatalf("%d lines, %d entries", len(lines), n)
	}
	for _, text := range []struct{ path, text string }{{path, strings.Join(lines[:n-1], "")}, {p.state, fmt.Sprintf("%s %d\n", v.Run, n-1)}} {
		if err := os.WriteFile(text.path, []byte(text.text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if v := p.run(exitDone, "done", "--run", v.Run); v.Outcome != "form" || string(v.Form) != `{"sum":3}` {
		t.Errorf("got %+v", v)
	}
	starts := 0
	for _, e := range p.entries(v.Run) {
		if e.Body.Kind() == log.KindModelStart {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("%d calls of the model", starts)
	}
}

func TestFilesOfAFormThatAreRefused(t *testing.T) {
	p := newPlace(t)
	for name, more := range map[string][]string{
		"no schema": {"--form", p.file("a", `{"type":"array"}`)},
		"no JSON":   {"--facts", p.file("b", `a: 1`)},
		"too long":  {"--facts", p.file("c", `"`+strings.Repeat("x", maxFacts)+`"`)},
		"no file":   {"--form", filepath.Join(p.logs, "none")},
	} {
		var out, errs bytes.Buffer
		if code := command(t.Context(), p.args(append(more, "--task", "Go.")...), streams{out: &out, errs: &errs}); code != exitWrong || errs.Len() == 0 {
			t.Errorf("%s: %d, %s", name, code, &errs)
		}
	}
}
