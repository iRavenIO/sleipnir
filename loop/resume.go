package loop

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

// maxResumes is how often a run is taken up at the same step before it ends.
const maxResumes = 3

const (
	textOlder   = "This call was not run, because the run goes on from an older copy. It may have been made already. Check before you send it again."
	textGivenUp = "This call was not run, because the program stopped three times at the same step."
	textCutRead = "This call was cut off when the program stopped."
)

// ErrNoRun says that the log is empty. If the run never began, Start with the same Create.Run begins it. If the log was
// lost, Start says so with ErrLogLost.
var ErrNoRun = errors.New("loop: the log is empty")

// ErrLogLost says that the log is empty, and that the keeper knows of calls that this run made. Begun again under its
// old id, it would make them a second time.
var ErrLogLost = errors.New("loop: the log is empty, but the run has made calls")

// ResumeOptions says what only the caller can know.
type ResumeOptions struct {
	// RestoredBefore says that logs were put back from a copy at this time. The keeper may have been put back with them,
	// and then only this can show that a log is an older one.
	RestoredBefore time.Time
}

// Resume takes a run up from its log. Go then goes on where the run stopped. It is also the way to a run that has
// ended, which a message opens again.
//
// A log that turns out to be an older copy of itself is not gone on with. Its calls are closed, none runs, and the run
// ends with CauseOlderCopy until a person sends a message.
func Resume(ctx context.Context, cfg Config, opt ResumeOptions) (*Run, error) {
	r, err := newRun(cfg, "", "")
	if err != nil {
		return nil, err
	}
	entries, err := cfg.Store.Read(ctx, 1)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, ErrNoRun
	}
	start, ok := entries[0].Body.(*log.Start)
	if !ok {
		return nil, fmt.Errorf("%w: it does not begin with start", ErrLog)
	}
	r.id, r.model, r.person, r.limits, r.window = start.Run, start.Model, start.Person, r.lower(start.Limits), start.Window
	for _, e := range entries {
		r.remember(e)
	}

	kept, known, err := cfg.Keeper.Last(ctx, r.id)
	if err != nil {
		return nil, fmt.Errorf("loop: the keeper: %w", err)
	}
	if r.refused() {
		return r, nil // the next message decides
	}
	if state := isOlder(entries, kept, known, opt.RestoredBefore); state != notOlder {
		return r, r.refuse(ctx, kept, state == refusalBegun)
	}
	if r.Ended() != nil {
		return r, nil
	}

	if _, err := r.append(ctx, &log.Resume{Program: cfg.Program, Open: open(entries)}); err != nil {
		return nil, err
	}
	if r.resumes() >= maxResumes {
		return r, r.end(ctx, CauseResumeLoop, textGivenUp)
	}
	return r, nil
}

// resumes counts how often the run was taken up since anything came of it. A model call that began does not count as
// something, because it may be what stops the program. While a question is open the run only waits, so then none counts.
func (r *Run) resumes() int {
	n := 0
	var o openEntries
	for _, e := range r.entries {
		o.see(e)
		switch body := e.Body.(type) {
		case *log.Resume:
			if body.Slept == 0 && len(o.asks) == 0 {
				n++
			}
		case *log.Assistant, *log.Compact, *log.ToolEnd, *log.User, *log.Answer:
			n = 0
		}
	}
	return n
}

func lastForm(entries []log.Entry) int {
	form := 0
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.Start:
			form = body.Fmt
		case *log.Retry:
			if body.Fmt != 0 {
				form = body.Fmt
			}
		}
	}
	return form
}

// openEntries follows a log and knows what nothing has closed yet.
type openEntries struct {
	model uint64
	calls map[uint64]log.CallRef
	asks  map[string]log.CallRef
}

func (o *openEntries) see(e log.Entry) {
	if o.calls == nil {
		o.calls, o.asks = map[uint64]log.CallRef{}, map[string]log.CallRef{}
	}
	switch body := e.Body.(type) {
	case *log.ModelStart:
		o.model = e.Seq
	case *log.Assistant, *log.Compact, *log.End:
		o.model = 0
	case *log.ToolStart:
		o.calls[e.Seq] = body.For
	case *log.ToolEnd:
		ref := o.calls[body.Start]
		if body.For != nil {
			ref = *body.For
		}
		delete(o.calls, body.Start)
		// A question is also closed when its call is.
		maps.DeleteFunc(o.asks, func(_ string, of log.CallRef) bool { return of == ref })
	case *log.Ask:
		o.asks[body.Ask] = body.For
	case *log.Answer:
		delete(o.asks, body.Ask)
	}
}

// open gives the entries that nothing has closed: a call of the model, calls of tools, questions.
func open(entries []log.Entry) []uint64 {
	var o openEntries
	for _, e := range entries {
		o.see(e)
	}
	out := []uint64{}
	for _, e := range entries {
		_, waits := o.calls[e.Seq]
		if ask, ok := e.Body.(*log.Ask); ok {
			_, waits = o.asks[ask.Ask]
		}
		if waits || e.Seq == o.model {
			out = append(out, e.Seq)
		}
	}
	return out
}

// startedCall is a call whose tool_start stands in the log.
type startedCall struct {
	seq    uint64
	effect log.Effect
	body   *log.ToolStart
}

// lastCalls is the last answer with what became of its calls.
type lastCalls struct {
	seq     uint64
	body    *log.Assistant
	started map[log.CallRef]startedCall
	closed  map[log.CallRef]bool
	open    int
}

func lastAnswer(entries []log.Entry) lastCalls {
	last := lastCalls{started: map[log.CallRef]startedCall{}, closed: map[log.CallRef]bool{}}
	at := len(entries) - 1
	for ; at >= 0; at-- {
		if body, ok := entries[at].Body.(*log.Assistant); ok {
			last.seq, last.body = entries[at].Seq, body
			break
		}
	}
	if last.body == nil {
		return last
	}
	for _, b := range last.body.Blocks {
		if b.Type == log.BlockToolCall {
			last.open++
		}
	}
	names := map[uint64]log.CallRef{}
	for _, e := range entries[at+1:] {
		switch body := e.Body.(type) {
		case *log.ToolStart:
			names[e.Seq] = body.For
			if body.For.In != 0 {
				continue
			}
			last.started[body.For] = startedCall{e.Seq, body.Effect, body}
		case *log.ToolEnd:
			ref := names[body.Start]
			if body.For != nil {
				ref = *body.For
			}
			if ref.In != 0 {
				continue
			}
			last.closed[ref] = true
			last.open--
		}
	}
	return last
}

// closeCalls closes the open calls of an answer and runs none.
func (r *Run) closeCalls(ctx context.Context, a lastCalls, unstarted string) error {
	if a.open == 0 {
		return nil
	}
	for i, b := range a.body.Blocks {
		ref := log.CallRef{Answer: a.seq, Block: i}
		if b.Type != log.BlockToolCall || a.closed[ref] {
			continue
		}
		var err error
		if start, ok := a.started[ref]; ok {
			if err = r.closeOuter(ctx, start.seq, unstarted); err == nil {
				err = r.lose(ctx, start)
			}
		} else {
			err = r.skip(ctx, ref, unstarted)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// lose closes a call that a crash cut off and that does not run again.
func (r *Run) lose(ctx context.Context, start startedCall) error {
	end := &log.ToolEnd{Start: start.seq, Outcome: log.OutcomeUnknown, Text: textCrashed}
	if start.effect == log.EffectRead {
		end.Outcome, end.Text = log.OutcomeInterrupted, textCutRead
	}
	_, err := r.append(ctx, end)
	return err
}
