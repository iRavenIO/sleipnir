package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

func TestARunWithAScript(t *testing.T) {
	const source = `{"source":"a = together([(\"read\", {\"path\": p}) for p in [\"a\", \"b\"]])\nw = write(path=\"c\", content=\"new\")\nprint(len([r for r in a if r.ok]), w.ok, w.text)"}`
	p := newPlace(t, calls("script", source), says("Done."), calls("script", source), says("Done."))
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(p.root, name), []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	offers := func(run string) bool {
		return slices.ContainsFunc(p.entries(run)[0].Body.(*log.Start).Tools, func(r log.ToolRef) bool { return r.Name == tool.ScriptName })
	}
	// No rule allows write, and nobody is there.
	p.rules(`{"agent":{"script":true,"tools":{"allow":["read"]}}}`)
	v := p.run(exitDone, "done", "--task", "Go.")
	ends := p.ends(v.Run)
	if !offers(v.Run) || p.has("c") || len(ends) != 4 || !strings.HasPrefix(ends[2], "denied ") || !strings.HasPrefix(ends[3], "ok 2 False ") {
		t.Errorf("%q", ends)
	}
	// The rule is gone when the run goes on.
	p.rules(`{"agent":{"tools":{"allow":["write"]}}}`)
	p.run(exitDone, "done", "--run", v.Run, "--message", "Go on.")
	if ends := p.ends(v.Run); len(ends) != 5 || !strings.HasPrefix(ends[4], "denied ") || p.has("c") {
		t.Errorf("%q", ends)
	}
	q := newPlace(t, says("Done."))
	q.rules(`{"agent":{"tools":{"allow":["script"]}}}`)
	if v := q.run(exitDone, "done", "--task", "Go."); slices.ContainsFunc(q.entries(v.Run)[0].Body.(*log.Start).Tools, func(r log.ToolRef) bool { return r.Name == tool.ScriptName }) {
		t.Error("the tool is offered without agent.script")
	}
}
