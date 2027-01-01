//go:build integration

package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/queue"

	service "github.com/iRavenIO/sleipnir/internal/api"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/internal/trace"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/tool/dial"
	"github.com/iRavenIO/sleipnir/tool/mcp/standin"
)

// asProgram makes the test binary the program, which may then reach the address in it. The real one reaches no server on
// this machine.
const asProgram = "SLEIPNIR_TEST_AS_PROGRAM"

// process stands for the test in such a process.
type process struct{ testing.TB }

func (process) Cleanup(func()) {}

func beProgram(ctx context.Context, address string) error {
	dial.AllowForTest(process{}, address)
	return Run(ctx, os.Args[1])
}

// saga keeps the spans that it gets.
type saga struct {
	mu    sync.Mutex
	spans []trace.Span
	from  map[string]bool // the tokens
}

func (s *saga) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct{ Spans []trace.Span }
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = append(s.spans, in.Spans...)
	s.from[r.Header.Get("Authorization")] = true
	w.WriteHeader(http.StatusAccepted)
}

// of counts the spans of a run by kind and name. One that came twice is one.
func (s *saga) of(run string) (names []string, from []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := map[string]string{}
	for _, one := range s.spans {
		if one.Session == run {
			all[one.Span] = one.Kind + " " + one.Name + " " + one.Status
		}
	}
	return slices.Sorted(maps.Values(all)), slices.Collect(maps.Keys(s.from))
}

// followTo gives the kinds of the entries of a run up to its end, as a client sees them that comes again after a gap.
func followTo(t *testing.T, base, token, id string, ask func(string)) (kinds []string) {
	t.Helper()
	last, seen := "", map[string]bool{}
	for {
		lines := bufio.NewScanner(openStream(t, base, token, id, last))
		lines.Buffer(nil, 32<<20)
		gap := false
		for lines.Scan() {
			if at, ok := strings.CutPrefix(lines.Text(), "id: "); ok {
				last = at
			}
			data, ok := strings.CutPrefix(lines.Text(), "data: ")
			if !ok {
				continue
			}
			var e struct {
				Type, Ask string
				Entry     struct{ Kind string }
			}
			must(t, json.Unmarshal([]byte(data), &e))
			switch e.Type {
			case "ask":
				if !seen[e.Ask] {
					seen[e.Ask] = true
					ask(e.Ask)
				}
			case "gap":
				gap = true
			case "entry":
				if kinds = append(kinds, e.Entry.Kind); e.Entry.Kind == string(log.KindEnd) {
					return kinds
				}
			}
		}
		if !gap {
			t.Fatalf("the stream ended without a gap: %v, %v", kinds, lines.Err())
		}
	}
}

// wholeWay is one run from its create to its end, with both parts of the program and no piece of the test between them.
// Then its user is deleted while another run is at work.
func (w *world) wholeWay(t *testing.T) {
	s := w.scene(t, calls("mcp__hands__look", "mcp__hands__pay"), says(), calls("mcp__hands__wait"), says())
	env := append(slices.Clone(w.env), "ODIN_TENANT_ID="+s.tenant, asProgram+"="+strings.TrimPrefix(w.toolsAt, "http://"))
	here := *w
	here.program = got(os.Executable())(t)
	base := here.service(t, API, env)
	here.service(t, Work, append(slices.Clone(env), "ODIN_BASE_URL="+s.variable("ODIN_BASE_URL"), "ODIN_KEYSERVICE_TOKEN_FILE="+w.tokenFile("work")))
	me := w.issuer.Token(t, map[string]any{"sub": s.user, "tid": s.tenant})
	create := func() string {
		status, made := ask(t, base, me, "POST", "/runs", `{"task":"`+marker+`","tools":["hands"]}`)
		if status != http.StatusCreated {
			t.Fatalf("%d %v", status, made)
		}
		return made["id"].(string)
	}
	yes := func(id string) func(string) {
		return func(question string) {
			if status, a := ask(t, base, me, "POST", "/runs/"+id+"/asks/"+question+"/answer", `{"verdict":"yes"}`); status != http.StatusNoContent {
				t.Errorf("an answer: %d %v", status, a)
			}
		}
	}

	id, asked := create(), 0
	kinds := followTo(t, base, me, id, func(question string) { asked++; yes(id)(question) })
	s.becomes(t, id, runs.Ended, loop.CauseDone, 20*time.Second)
	count := map[string]int{}
	for _, k := range kinds {
		count[k]++
	}
	if asked != 2 || count["ask"] != 2 || count["answer"] != 2 || count["tool_start"] != 2 || count["tool_end"] != 2 || count["assistant"] != 2 || kinds[0] != "start" {
		t.Errorf("%d questions, and followed %v", asked, kinds)
	}
	if w.hands.Ran("look") != 1 || w.hands.Ran("pay") != 1 || len(w.hands.Wrong()) != 0 {
		t.Errorf("look %d, pay %d, %v", w.hands.Ran("look"), w.hands.Ran("pay"), w.hands.Wrong())
	}
	want := []string{"step turn ok", "step turn ok", "tool execute_tool mcp__hands__look ok", "tool execute_tool mcp__hands__pay ok"}
	s.until(t, 15*time.Second, "the spans", func() bool {
		names, _ := s.saga.of(id)
		steps := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == "agent invoke_agent sleipnir ok" })
		return len(steps) < len(names) && slices.Equal(steps, want)
	})
	if _, from := s.saga.of(id); len(from) != 1 || from[0] != "Bearer "+ofRun+"-"+id {
		t.Errorf("the spans came with %d tokens, or not with that of the run", len(from))
	}
	s.saga.mu.Lock()
	if all := got(json.Marshal(s.saga.spans))(t); bytes.Contains(all, []byte(marker)) {
		t.Error("a span holds a text of the run")
	}
	s.saga.mu.Unlock()

	busy := create()
	s.until(t, 20*time.Second, "the question", func() bool {
		_, open := ask(t, base, me, "GET", "/runs/"+busy+"/asks", "")
		list, _ := open["asks"].([]any)
		if len(list) == 1 {
			yes(busy)(list[0].(map[string]any)["ask"].(string))
		}
		return len(list) == 1
	})
	s.until(t, 20*time.Second, "the call that lasts", func() bool { return w.hands.Ran("wait") == 1 })

	heimdall := got(queue.Open(w.stack.Var("ODIN_QUEUE_URL"), s.tenant))(t)
	t.Cleanup(heimdall.Close)
	must(t, heimdall.Publish(t.Context(), service.UserDeleted, queue.Actor{}, map[string]string{"user": s.user}))
	s.until(t, 60*time.Second, "nothing is left of the user", func() bool {
		rows := w.query(t, fmt.Sprintf("SELECT id FROM sleipnir_runs WHERE owner_id = '%s'", s.user))
		return len(rows) == 0 && len(s.names(t, id)) == 0 && len(s.names(t, busy)) == 0
	})
	for _, run := range []string{id, busy} {
		if _, ended := w.heimdall.of(run); ended == 0 {
			t.Error("a credential was not ended")
		}
	}
}

// newHands is an MCP server whose tool wait does not come back while the client is there.
func newHands(t *testing.T) (*standin.Server, string) {
	t.Helper()
	hands := &standin.Server{}
	for _, name := range []string{"look", "pay", "wait"} {
		hands.Tools = append(hands.Tools, standin.Tool{Name: name, Description: "Does " + name + ".", Schema: []byte(`{"type":"object"}`)})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		said := httptest.NewRecorder()
		hands.ServeHTTP(said, r)
		if strings.Contains(said.Body.String(), "wait ran") {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Minute):
			}
		}
		maps.Copy(w.Header(), said.Header())
		w.WriteHeader(said.Code)
		_, _ = w.Write(said.Body.Bytes())
	}))
	t.Cleanup(server.Close)
	return hands, server.URL
}
