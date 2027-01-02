package form

import (
	"strings"
	"testing"
)

func TestFormsThatAreRefused(t *testing.T) {
	for name, text := range map[string]string{
		"no JSON":              `{`,
		"two values":           `{"type":"object"} {}`,
		"null":                 `null`,
		"no type":              `{"properties":{}}`,
		"another type":         `{"type":"array"}`,
		"a wrong schema":       `{"type":"object","properties":{"a":{"type":"strange"}}}`,
		"a file":               `{"type":"object","properties":{"a":{"$ref":"file:///etc/hosts"}}}`,
		"a file beside it":     `{"type":"object","properties":{"a":{"$ref":"other.json"}}}`,
		"an address":           `{"type":"object","properties":{"a":{"$ref":"https://example.com/a.json"}}}`,
		"a pattern that fails": `{"type":"object","properties":{"a":{"type":"string","pattern":"("}}}`,
		"too long":             `{"type":"object","title":"` + strings.Repeat("x", Max) + `"}`,
	} {
		if _, err := Read([]byte(text)); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

func TestTheMistakesOfAValue(t *testing.T) {
	f, err := Read([]byte(`{"type":"object","properties":{"list":{"type":"array","items":{"$ref":"#/$defs/n"}}},"required":["list"],"$defs":{"n":{"type":"integer"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		`{"list":[1,2]}`:       "",
		`{"list":[1,"2",3.5]}`: "- /list/1: got string, want integer\n- /list/2: got number, want integer",
		`{}`:                   "- /: missing property 'list'",
		`x`:                    "It is no JSON.",
		``:                     "It is no JSON.",
	} {
		if got := f.Wrong(value); got != want {
			t.Errorf("%s: got %q", value, got)
		}
	}
	if got := f.Wrong(`{"list":[` + strings.Repeat(`"x",`, 99) + `"x"]}`); strings.Count(got, "\n") != maxWrong-1 {
		t.Errorf("the model reads %d lines", strings.Count(got, "\n")+1)
	}
}
