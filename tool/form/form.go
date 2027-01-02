// Package form is the way out of a run that has to end with a value: the value fits a JSON schema, or the model says that it
// cannot give one.
package form

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

// The two ways out. No other tool of a run can have these names.
const (
	HandInName = "hand_in"
	CannotName = "cannot"
)

const (
	// Max is how many bytes a form may have.
	Max = 64 << 10
	// maxWrong is how many mistakes the model reads at once.
	maxWrong = 20
)

const cannot = `{"type":"object","properties":{"reason":{"type":"string","minLength":1,"description":"One sentence."},` +
	`"missing":{"type":"array","items":{"type":"string"},"description":"What you would have needed."}},` +
	`"required":["reason","missing"],"additionalProperties":false}`

// Form is a schema that a value is compared with.
type Form struct {
	text   jsontext.Value
	schema *jsonschema.Schema
}

// Read reads a form. It is a JSON schema of an object, and names nothing outside itself.
func Read(text []byte) (*Form, error) {
	if len(text) > Max {
		return nil, fmt.Errorf("a form has at most %d bytes", Max)
	}
	var root struct {
		Type any `json:"type"`
	}
	if err := json.Unmarshal(text, &root); err != nil {
		return nil, err
	}
	if root.Type != "object" {
		return nil, errors.New(`a form has the type "object"`)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(text))
	if err != nil {
		return nil, err
	}
	const at = "form:///form.json"
	c := jsonschema.NewCompiler()
	c.UseLoader(jsonschema.SchemeURLLoader{}) // it reads no file and no address
	if err := c.AddResource(at, doc); err != nil {
		return nil, err
	}
	schema, err := c.Compile(at)
	if err != nil {
		return nil, err
	}
	return &Form{text: jsontext.Value(text).Clone(), schema: schema}, nil
}

// wrong compares a value with a schema and gives its mistakes by their paths, or nothing.
func wrong(schema *jsonschema.Schema, value jsontext.Value) string {
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(value))
	if err != nil {
		return "It is no JSON."
	}
	var bad *jsonschema.ValidationError
	if err = schema.Validate(v); err == nil {
		return ""
	} else if !errors.As(err, &bad) {
		return "It cannot be compared with the schema."
	}
	var lines []string
	english := message.NewPrinter(language.English)
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 && len(lines) < maxWrong {
			lines = append(lines, fmt.Sprintf("- /%s: %s", strings.Join(e.InstanceLocation, "/"), e.ErrorKind.LocalizedString(english)))
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(bad)
	return strings.Join(lines, "\n")
}

// Wrong gives the mistakes of a value by their paths, or nothing if it fits.
func (f *Form) Wrong(value string) string { return wrong(f.schema, jsontext.Value(value)) }

// Tools gives the two ways out.
func (f *Form) Tools() []tool.Tool {
	no, err := Read([]byte(cannot))
	if err != nil {
		panic(err)
	}
	return []tool.Tool{
		&way{HandInName, "Hands in the result of the work and ends the run. Call it once, alone, when the work is done. The arguments are the result.", f},
		&way{CannotName, "Ends the run without a result. Call it when the work cannot be done with what you have. Do not hand in a value that you have made up.", no},
	}
}

type way struct {
	name, text string
	form       *Form
}

func (w *way) Name() string           { return w.name }
func (w *way) Description() string    { return w.text }
func (w *way) Schema() jsontext.Value { return w.form.text }
func (w *way) Effect() log.Effect     { return log.EffectRead }

func (w *way) Run(_ context.Context, call tool.Call) (tool.Result, error) {
	if mistakes := wrong(w.form.schema, call.Args); mistakes != "" {
		return tool.Result{}, &tool.Failed{Text: "It does not fit:\n" + mistakes}
	}
	return tool.Result{Text: "It was handed in."}, nil
}
