package trace

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

const secret = "a text of the run"

// entries are a log: a turn with two calls, of which the second waits for a person, the answer, a last turn, the end, and a
// message that opens the run again.
func entries() (out []log.Entry) {
	at := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for i, body := range []log.Body{
		&log.Start{Run: "slr_1", Model: "m"}, &log.User{Text: secret},
		&log.ModelStart{Call: 1}, &log.Assistant{Raw: secret}, // 3, 4
		&log.ToolStart{Tool: "look", Call: "call_1", Args: secret}, &log.ToolEnd{Start: 5, Outcome: log.OutcomeError, Text: secret},
		&log.Ask{Ask: "ask_1", Tool: "pay", Args: secret},
		&log.Answer{Ask: "ask_1", By: log.ByPerson, Words: secret}, // 8
		&log.ToolStart{Tool: "pay", Call: "call_2"}, &log.ToolEnd{Start: 9, Outcome: log.OutcomeOK},
		&log.ModelStart{Call: 2}, &log.ModelStart{Call: 3}, &log.Assistant{}, // the first call got no answer
		&log.End{Result: log.ResultCompleted, Cause: "done", Sentence: secret}, // 14
		&log.User{Text: secret},
	} {
		out = append(out, log.Entry{Seq: uint64(i + 1), At: at.Add(time.Duration(i) * time.Second), Body: body})
	}
	return out
}

func short(s Span) string {
	return fmt.Sprintf("%s %s %s %d", s.Kind, s.Name, s.Status, s.Ms/1000)
}

func TestSpans(t *testing.T) {
	r := New("slr_1")
	var got []string
	var all []Span
	for _, e := range entries() {
		r.See(e)
		if e.Body.Kind() == log.KindAsk {
			r.Rest()
		}
		for _, s := range r.Take() {
			all, got = append(all, s), append(got, short(s))
		}
	}
	want := "tool execute_tool look error 1,step turn ok 4,agent invoke_agent sleipnir ok 6," +
		"agent invoke_agent sleipnir ok 6," + // the same again, when the answer came
		"tool execute_tool pay ok 1,step turn error 1,step turn ok 2,agent invoke_agent sleipnir ok 6"
	if strings.Join(got, ",") != want {
		t.Fatalf("\n%s\nand not\n%s", strings.Join(got, ","), want)
	}
	first, second := all[2], all[7]
	if first.Span != all[3].Span || first.At != all[3].At {
		t.Error("a span that is sent twice is not one")
	}
	if all[0].Parent != all[1].Span || all[1].Parent != first.Span || all[4].Parent != second.Span || first.Parent != "" {
		t.Errorf("the parents: %+v", all)
	}
	if all[0].Trace != first.Trace || all[4].Trace != second.Trace || first.Trace == second.Trace {
		t.Error("the traces")
	}
	if second.Meta["odin_link"] != first.Trace+"/"+first.Span || second.Meta["cause"] != "done" || first.Meta["odin_link"] != "" {
		t.Errorf("%v and %v", first.Meta, second.Meta)
	}
	if all[0].Meta["tool_name"] != "look" || all[0].Meta["tool_call_id"] != "call_1" || all[0].Meta["operation_name"] != "execute_tool" {
		t.Error(all[0].Meta)
	}
	if text, err := json.Marshal(all); err != nil || strings.Contains(string(text), secret) {
		t.Errorf("a span holds a text of the run, %v", err)
	}
	// The message after the end began a trace, and a call of a model belongs to it.
	if trace, span := r.Now(); trace == second.Trace || len(trace) != 32 || len(span) != 16 {
		t.Error(trace, span)
	}
}

// A worker that takes the run over goes on with the same trace, and tells only what ends from then on.
func TestTakenOver(t *testing.T) {
	log := entries()
	whole := New("slr_1")
	for _, e := range log[:5] {
		whole.See(e)
	}
	other := New("slr_1")
	other.Replay(log[:5])
	other.Replay(log[:5])
	a, b := whole.Now()
	if c, d := other.Now(); a != c || b != d {
		t.Error("another trace")
	}
	whole.See(log[5])
	other.See(log[5])
	if got, want := fmt.Sprint(other.Take()), fmt.Sprint(whole.Take()); got != want {
		t.Errorf("%s and not %s", got, want)
	}
}

func TestCut(t *testing.T) {
	if got := cut("aéé", 4); got != "aé" {
		t.Errorf("%q", got)
	}
}

// saga stands for the service.
type saga struct {
	mu     sync.Mutex
	status int
	got    []int
}

func (s *saga) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var in struct{ Spans []Span }
	_ = json.NewDecoder(r.Body).Decode(&in)
	rec := httptest.NewRecorder()
	if r.Header.Get("Authorization") != "Bearer token" || r.URL.Path != "/saga/v1/spans" {
		rec.WriteHeader(http.StatusTeapot)
		return rec.Result(), nil
	}
	rec.WriteHeader(s.status)
	s.got = append(s.got, len(in.Spans))
	return rec.Result(), nil
}

func TestKeep(t *testing.T) {
	for name, c := range map[string]struct {
		first, then int
		got         string
		dropped     int64
	}{
		"taken":         {202, 202, "[100 50 1]", 0},
		"away at first": {503, 202, "[100 100 51]", 0},
		"away":          {503, 503, "[100 100]", 151},
		"refused":       {403, 202, "[100]", 151},
		"no such route": {404, 404, "[100]", 151},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				there := &saga{status: c.first}
				was := client
				client = &http.Client{Transport: there}
				defer func() { client = was }()
				r, s := New("slr_1"), &Saga{Base: "http://odin"}
				ctx, stop := context.WithCancel(t.Context())
				ended := make(chan struct{})
				r.done = make([]Span, 150)
				go func() {
					s.Keep(ctx, r, func(context.Context) (string, error) { return "token", nil })
					close(ended)
				}()
				time.Sleep(sendEvery + time.Second)
				there.mu.Lock()
				there.status = c.then
				there.mu.Unlock()
				r.mu.Lock()
				r.done = append(r.done, Span{})
				r.mu.Unlock()
				stop()
				<-ended
				if fmt.Sprint(there.got) != c.got || s.Dropped.Load() != c.dropped {
					t.Errorf("sent %v, dropped %d", there.got, s.Dropped.Load())
				}
			})
		})
	}
}
