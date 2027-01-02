package loop

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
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
	// Anew says what holds for this start, whatever the log says. It is for a log that lies where others can write. With
	// it, no yes that stands in the log or waits in the inbox counts any more, and a question is asked again. A call that
	// began goes on only if the policy allows it without a question. The run gets a mark, as if it had read text from
	// outside. What the log says was done counts against the limits as before.
	Anew *Anew
}

// Anew takes the place of what a log says about the rules of its run.
type Anew struct {
	Limits log.Limits // as in Create
	Person bool
}

// Resume takes a run up from its log. Go then goes on where the run stopped. It is also the way to a run that has
// ended, which a message opens again.
//
// A log that turns out to be an older copy of itself is not gone on with. Its calls are closed, none runs, and the run
// ends with CauseOlderCopy until a person sends a message.
func Resume(ctx context.Context, cfg Config, opt ResumeOptions) (*Run, error) {
	r, err := newRun(cfg, "")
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
	if start.Form != "" {
		text, err := cfg.Store.GetBlob(ctx, start.Form, 0, -1)
		if err != nil {
			return nil, err
		}
		if err := r.giveForm(text, start.OnlyForm); err != nil {
			return nil, err
		}
	}
	r.id, r.person, r.limits, r.now = start.Run, start.Person, r.lower(start.Limits), Current(entries)
	if cfg.Doors != nil {
		if r.door, err = cfg.Doors(r.now.Door); err != nil {
			return nil, fmt.Errorf("loop: the door %s: %w", r.now.Door, err)
		}
	}
	for _, e := range entries {
		r.remember(e)
	}
	r.restored = opt.RestoredBefore
	if start.Parent != nil {
		r.depth = start.Parent.Depth
	}
	calls, moved := r.below(ctx, r.id, entries)
	if cfg.parent == nil { // otherwise the root has counted them
		r.tree.calls = r.calls + calls
	}
	if opt.Anew != nil {
		if err := r.anew(ctx, *opt.Anew); err != nil {
			return nil, err
		}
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
	if r.doubts {
		if err := r.mark(ctx, 0, causeTakenUp); err != nil {
			return nil, err
		}
	}
	if r.resumes(moved) >= maxResumes {
		return r, r.end(ctx, CauseResumeLoop, textGivenUp)
	}
	return r, nil
}

// anew stops trusting the log for this start.
func (r *Run) anew(ctx context.Context, a Anew) error {
	limits, err := fillLimits(a.Limits)
	if err != nil {
		return err
	}
	r.limits, r.person = r.lower(limits), a.Person
	r.doubts, r.upTo = true, uint64(len(r.entries))
	items, err := r.cfg.Store.Items(ctx)
	if err != nil {
		return fmt.Errorf("loop: the inbox: %w", err)
	}
	for _, it := range items {
		if body, err := log.ParseItem(it); err != nil || body.Kind() != log.KindAnswer {
			continue
		}
		if err := r.cfg.Store.DoneItem(ctx, it.ID); err != nil {
			return fmt.Errorf("loop: the inbox: %w", err)
		}
	}
	return nil
}

// mayGoOn says whether a call that began before the program stopped may run again.
func (r *Run) mayGoOn(t knownTool, began log.Effect, b log.Block) bool {
	d := r.judgeCall(b.Tool, b.Args).Decision
	return t.effect == began && t.effect != log.EffectOnce && d != policy.Deny && (!r.doubts || d == policy.Allow)
}

// resumes counts how often the run was taken up since anything came of it. A model call that began does not count as
// something, because it may be what stops the program. While a question is open the run only waits, so then none counts.
// moved is when a run below this one came forward last: a run that waits for a subagent writes nothing itself.
func (r *Run) resumes(moved time.Time) int {
	n := 0
	var o openEntries
	for _, e := range r.entries {
		o.see(e)
		switch body := e.Body.(type) {
		case *log.Resume:
			if e.At.Before(moved) {
				n = 0
			} else if body.Slept == 0 && len(o.asks) == 0 {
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

// OpenAsks gives the questions of a log that wait for an answer, for a program that shows a run and does not hold it.
func OpenAsks(entries []log.Entry) (out []log.Entry) {
	waits := open(entries)
	for _, e := range entries {
		if e.Body.Kind() == log.KindAsk && slices.Contains(waits, e.Seq) {
			out = append(out, e)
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
	// keepAgents leaves the calls of subagents open.
	keepAgents bool
	closed     map[log.CallRef]bool
	open       int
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
			if a.keepAgents && isAgent(r.tools[b.Tool].Tool) {
				continue
			}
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
