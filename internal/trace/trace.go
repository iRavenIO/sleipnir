// Package trace makes the spans of a run from its log, and sends them to Saga. They hold names, numbers and ids and never
// a text of the run.
//
// Everything in a span comes from the log, its ids too. So a worker that takes a run over goes on with the same trace, and
// a span that is sent twice is one.
package trace

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

// Span is one in the form of Saga.
type Span struct {
	Trace   string            `json:"trace"`
	Span    string            `json:"span"`
	Parent  string            `json:"parent,omitempty"`
	Kind    string            `json:"kind"`
	Name    string            `json:"name"`
	At      string            `json:"at"`
	Ms      int64             `json:"ms"`
	Status  string            `json:"status"`
	Session string            `json:"session"`
	Tags    map[string]string `json:"tags"`
	Meta    map[string]string `json:"meta"`
}

// maxMs is the longest span that Saga takes.
const maxMs = int64(24 * time.Hour / time.Millisecond)

// open is a span that has not ended.
type open struct {
	s    Span
	from time.Time
}

// Run makes the spans of one run. A run is one trace or several: each time that it goes on after its end or after an
// answer, which can take days, a new one begins. Its first span names the first span of the trace before.
type Run struct {
	id string

	mu    sync.Mutex
	last  log.Entry // the newest
	part  uint64    // the entry with which the present trace began
	root  *open
	step  *open
	tools map[uint64]*open
	done  []Span
}

// New is a run without entries.
func New(run string) *Run { return &Run{id: run, tools: map[uint64]*open{}} }

func (r *Run) name(of string, seq uint64, length int) string {
	sum := sha256.Sum256([]byte(of + "/" + r.id + "/" + strconv.FormatUint(seq, 10)))
	return hex.EncodeToString(sum[:length])
}

func (r *Run) begin(kind, name, parent string, e log.Entry, meta map[string]string) *open {
	meta["odin_run"] = r.id
	return &open{from: e.At, s: Span{Trace: r.name("trace", r.part, 16), Span: r.name(kind, e.Seq, 8), Parent: parent, Kind: kind,
		Name: cut(name, 200), At: e.At.UTC().Format(time.RFC3339Nano), Status: "ok", Session: r.id,
		Tags: map[string]string{"run": r.id}, Meta: meta}}
}

func (r *Run) end(o *open, at time.Time) {
	o.s.Ms = min(max(0, at.Sub(o.from).Milliseconds()), maxMs)
	r.done = append(r.done, o.s)
}

// Replay takes the entries of a log that is taken up. What ended before a worker had the run is not told again.
func (r *Run) Replay(entries []log.Entry) {
	r.mu.Lock()
	first := r.root == nil
	r.mu.Unlock()
	for _, e := range entries {
		r.See(e)
	}
	if first {
		r.Take()
	}
}

// See takes the next entry of the log, from the first one on.
func (r *Run) See(e log.Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e.Seq <= r.last.Seq {
		return
	}
	_, answered := e.Body.(*log.Answer)
	after := r.last.Seq > 0 && r.last.Body.Kind() == log.KindEnd
	if r.root == nil || answered || after {
		meta := map[string]string{"operation_name": "invoke_agent", "agent_name": "sleipnir"}
		if r.root != nil {
			meta["odin_link"] = r.root.s.Trace + "/" + r.root.s.Span
			if !after { // the end closed them
				r.close(r.last.At)
			}
		}
		r.part = e.Seq
		r.root, r.step = r.begin("agent", "invoke_agent sleipnir", "", e, meta), nil
	}
	r.last = e
	switch body := e.Body.(type) {
	case *log.ModelStart:
		r.endStep(e.At)
		r.step = r.begin("step", "turn", r.root.s.Span, e, map[string]string{"model_call": strconv.Itoa(body.Call)})
		r.step.s.Status = "error" // until its answer comes
	case *log.Assistant:
		if r.step != nil {
			r.step.s.Status = "ok"
		}
	case *log.ToolStart:
		r.tools[e.Seq] = r.begin("tool", "execute_tool "+body.Tool, r.parent(), e,
			map[string]string{"operation_name": "execute_tool", "tool_name": cut(body.Tool, 256), "tool_call_id": cut(body.Call, 256)})
	case *log.ToolEnd:
		if o := r.tools[body.Start]; o != nil {
			if body.Outcome != log.OutcomeOK {
				o.s.Status = "error"
			}
			o.s.Meta["outcome"] = string(body.Outcome)
			r.end(o, e.At)
			delete(r.tools, body.Start)
		}
	case *log.End:
		if body.Result == log.ResultFailed {
			r.root.s.Status = "error"
		}
		r.root.s.Meta["cause"] = cut(body.Cause, 256)
		r.close(e.At)
	}
}

func (r *Run) endStep(at time.Time) {
	if r.step != nil {
		r.end(r.step, at)
		r.step = nil
	}
}

// close ends the step and the first span.
func (r *Run) close(at time.Time) {
	r.endStep(at)
	r.end(r.root, at)
}

// Rest ends what is open for a run that waits for a person. What comes after makes a new trace.
func (r *Run) Rest() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.root != nil && r.last.Body.Kind() != log.KindEnd {
		r.close(r.last.At)
	}
}

func (r *Run) parent() string {
	if r.step != nil {
		return r.step.s.Span
	}
	return r.root.s.Span
}

// Now gives the trace and the span to which a call of a model belongs that is made now.
func (r *Run) Now() (trace, span string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.root == nil {
		return "", ""
	}
	return r.root.s.Trace, r.parent()
}

// Take gives the spans that have ended since the last time.
func (r *Run) Take() []Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.done
	r.done = nil
	return out
}

// cut takes the first bytes of a name, without half a letter at its end.
func cut(s string, most int) string {
	if len(s) <= most {
		return s
	}
	for most > 0 && s[most]&0xc0 == 0x80 {
		most--
	}
	return s[:most]
}
