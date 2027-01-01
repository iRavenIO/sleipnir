package main

import (
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
)

// The model stands in for both runs, so its answers come in the order of their requests.
func TestARunWithASubagent(t *testing.T) {
	p := newPlace(t, calls("agent", `{"task":"Write f."}`), writes("f"), says("It is written."), says("Done."))
	p.rules(`{"agent":{"tools":{"allow":["agent","write"]},"subagents":{"max":1}}}`)
	v := p.run(exitDone, "done", "--task", "Go.")
	if ends := p.ends(v.Run); !p.has("f") || len(ends) != 1 || ends[0] != "ok It is written." {
		t.Errorf("%q", ends)
	}
	for _, e := range p.entries(v.Run) {
		if start, ok := e.Body.(*log.ToolStart); ok {
			sub := p.entries(log.ChildRunID(v.Run, e.Seq))
			if begun := sub[0].Body.(*log.Start); begun.Parent == nil || begun.Parent.Run != v.Run || start.Tool != "agent" {
				t.Errorf("the subagent has the parent %+v", begun.Parent)
			}
		}
	}
	q := newPlace(t, calls("agent", `{"task":"Write f."}`), says("Done."))
	q.rules(`{"agent":{"tools":{"allow":["write"]}}}`)
	if ends := q.ends(q.run(exitDone, "done", "--task", "Go.").Run); len(ends) != 1 || !strings.HasPrefix(ends[0], "denied ") {
		t.Errorf("without a rule: %q", ends)
	}
	for _, text := range []string{`{"agent":{"subagents":{"depth":3}}}`, `{"agent":{"subagents":{"max":5}}}`, `{"agent":{"subagents":{"max":-1}}}`} {
		if _, err := policy.Read([]byte(text)); err == nil {
			t.Errorf("%s was taken", text)
		}
	}
}
