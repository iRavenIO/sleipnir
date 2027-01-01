package loop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

// recovering is a tool that knows by the name of a call whether it ran.
type recovering struct {
	*testtools.Tool
	knows bool
}

func (c recovering) Recover(_ context.Context, call tool.Call) (tool.Result, error) {
	if !c.knows {
		return tool.Result{}, &tool.Unknown{Err: errors.New("no")}
	}
	for _, old := range c.Calls() {
		if old.Name == call.Name {
			return tool.Result{Text: "It was sent.", Outside: true}, nil
		}
	}
	return tool.Result{}, &tool.Failed{Text: "It never came here."}
}

func TestACallThatIsAskedForAfterACrash(t *testing.T) {
	for _, knows := range []bool{true, false} {
		for _, inner := range []bool{false, true} {
			for _, kept := range []bool{false, true} {
				found, never := 0, 0
				for k, died := 1, true; died; k++ {
					var bench testtools.Bench
					send := recovering{bench.New("send", log.EffectOnce, nil), knows}
					script := []fake.Step{letters(1), done}
					if inner {
						script = oneRecipe
					}
					w := newWorld(t, script, send, newRecipe([2]string{"send", `{"n":1}`}))
					died = w.live(k, kept)
					w.live(0, false)
					outcome := w.outcomes()[0]
					runs := send.Runs()
					if runs > 1 {
						t.Fatalf("write %d: sent %d times", k, runs)
					}
					if !knows {
						continue
					}
					if want := map[int]log.Outcome{0: log.OutcomeError, 1: log.OutcomeOK}[runs]; outcome != want {
						t.Errorf("inner %v, write %d: sent %d times and %s", inner, k, runs, outcome)
					}
					for i, e := range w.entries() {
						end, ok := e.Body.(*log.ToolEnd)
						if !ok || i == 0 {
							continue
						}
						switch {
						case strings.Contains(end.Text, "It was sent."):
							found++
							if !slices.ContainsFunc(w.entries()[:i], func(e log.Entry) bool { return e.Body.Kind() == log.KindMark }) {
								t.Errorf("write %d: no mark before the result", k)
							}
						case strings.Contains(end.Text, "It never came here."):
							never++
						}
					}
				}
				if knows && (!kept && found == 0 || kept && never == 0) {
					t.Errorf("inner %v, kept %v: found %d, never %d", inner, kept, found, never)
				}
			}
		}
	}
}
