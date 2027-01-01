package host

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

const good = `{"name":"host__x","description":"Does it.","schema":{"type":"object"},"effect":"once"}`

func TestRead(t *testing.T) {
	specs, err := Read([]byte("[" + good + "]"))
	if err != nil || len(specs) != 1 || specs[0].Effect != log.EffectOnce || specs[0].TimeoutSeconds != defaultTimeout {
		t.Fatalf("%+v, %v", specs, err)
	}
	for name, list := range map[string]string{
		"no list":            good,
		"no prefix":          "[" + strings.Replace(good, "host__x", "write", 1) + "]",
		"only the prefix":    "[" + strings.Replace(good, "host__x", "host__", 1) + "]",
		"a letter":           "[" + strings.Replace(good, "host__x", "host__x y", 1) + "]",
		"two equal names":    "[" + good + "," + good + "]",
		"no description":     "[" + strings.Replace(good, "Does it.", "", 1) + "]",
		"a list as a schema": "[" + strings.Replace(good, `{"type":"object"}`, `[]`, 1) + "]",
		"a text as a schema": "[" + strings.Replace(good, `"type":"object"`, `"type":"string"`, 1) + "]",
		"no schema":          `[{"name":"host__x","description":"d","effect":"once"}]`,
		"no effect":          "[" + strings.Replace(good, "once", "", 1) + "]",
		"the class outer":    "[" + strings.Replace(good, "once", "outer", 1) + "]",
		"an unknown member":  "[" + strings.Replace(good, `"effect"`, `"efect":"read","effect"`, 1) + "]",
		"too long a time":    "[" + strings.Replace(good, `"effect"`, `"timeout_seconds":1801,"effect"`, 1) + "]",
	} {
		if specs, err := Read([]byte(list)); err == nil {
			t.Errorf("%s was read as %+v", name, specs)
		}
	}
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, c := range map[string]struct {
		answer  Answer
		err     error
		text    string
		failed  bool // the call changed nothing
		unknown bool
	}{
		"done":     {answer: Answer{Done, "7"}, text: "7"},
		"error":    {answer: Answer{Failed, "no"}, text: "no", failed: true},
		"unknown":  {answer: Answer{Outcome: Unknown}, unknown: true},
		"other":    {answer: Answer{Outcome: "fine"}, unknown: true},
		"lost":     {err: errors.New("lost"), unknown: true},
		"not sent": {err: ErrNotSent, failed: true},
	} {
		var asked Request
		one := Tools([]Spec{{Name: "host__x", Outside: true, Recover: true, TimeoutSeconds: 1}}, func(_ context.Context, r Request) (Answer, error) {
			asked = r
			return c.answer, c.err
		})[0].(*Tool)
		result, err := one.Run(t.Context(), tool.Call{Name: "slr_x/3", Args: jsontext.Value(`{}`)})
		var failed *tool.Failed
		var unknown *tool.Unknown
		if errors.As(err, &failed) != c.failed || errors.As(err, &unknown) != c.unknown || result.Text != c.text || (c.text != "") != result.Outside {
			t.Errorf("%s: %+v, %v", name, result, err)
		}
		if asked.Method != MethodTool || asked.Call != "slr_x/3" || asked.Tool != "host__x" {
			t.Errorf("asked %+v", asked)
		}
		// To ask for the outcome and not to come through says nothing about the call.
		if _, err := one.Recover(t.Context(), tool.Call{}); errors.Is(c.err, ErrNotSent) && !errors.As(err, &unknown) || asked.Method != MethodOutcome {
			t.Errorf("%s: %v, asked %+v", name, err, asked)
		}
	}
	slow := Tools([]Spec{{Name: "host__x", TimeoutSeconds: 1}}, func(ctx context.Context, _ Request) (Answer, error) {
		<-ctx.Done()
		return Answer{}, context.Cause(ctx)
	})[0]
	if _, err := slow.Run(t.Context(), tool.Call{}); err == nil || !strings.Contains(err.Error(), "in time") {
		t.Errorf("got %v", err)
	}
}
