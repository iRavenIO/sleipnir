package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

// Fixed texts for the model about calls that did not come to a result.
const (
	textUnknown  = "This call was started, and its result did not arrive. It may or may not have taken effect. Check before you do it again."
	textCrashed  = "This call was started, and the program stopped before its result was kept. It may or may not have taken effect. Check before you do it again."
	textNoNote   = "This call was not run, because the program could not keep a note that it starts. Try it again later."
	textLostRead = "This call was tried twice, and its result did not arrive."
	textCutOff   = "The answer was cut off, so this call may be incomplete. It was not run. Send it again."
	textNotRun   = "This call was not run, because the answer that holds it did not end as it should."
	textStopped  = "This call was stopped before it began."
	textCutShort = "This call was stopped before it was over."
	textNoObject = "The arguments of this call are not a JSON object. It was not run."
)

// maxSideBySide is how many calls of the class read run at once.
const maxSideBySide = 8

// Go goes on with the run until it ends, and gives that end. Each end has one of the causes named above. A message that
// waits is taken before the next question to the model, never between a question and its answer. When a run has ended, a
// message that waits opens it again; without one, Go gives the old end once more.
//
// When the context ends, every open call is closed, the run does not end, and Resume takes it up again. It also goes on
// after an error of the store, if there is one.
func (r *Run) Go(ctx context.Context) (*log.End, error) {
	for {
		awake, cancel := context.WithCancelCause(ctx)
		r.watch(awake, cancel)
		err := r.steps(awake)
		cause := context.Cause(awake)
		cancel(nil)
		if err == nil {
			return r.Ended(), nil
		}
		if r.failure() != nil {
			return nil, err
		}
		var must *endError
		// If the run is at its end anyway, it ends, also when the caller stops it in the same moment.
		if ctx.Err() != nil && !errors.As(err, &must) {
			return nil, r.leave(ctx, err)
		}
		switch {
		case errors.As(err, &must), errors.As(cause, &must):
			if err := r.end(ctx, must.cause, textEnded); err != nil {
				return nil, err
			}
			if ctx.Err() != nil {
				return r.Ended(), nil // no time to look for another message
			}
		case errors.Is(err, errSignal), errors.Is(cause, errSignal): // whatever was in flight is closed, and the signal is taken next
		case errors.Is(err, errSlept), errors.Is(cause, errSlept):
			// Whoever was on the other side of a call has given up long ago. The calls are closed, and the run goes on. In
			// a run that has ended nothing was in flight, and its end stays the last entry until a message opens it.
			if err := r.noteSleep(ctx); err != nil {
				return nil, err
			}
		default:
			return nil, err
		}
	}
}

// leave closes what is open when the caller has ended the context. The run itself does not end.
func (r *Run) leave(ctx context.Context, err error) error {
	last := lastAnswer(r.entries)
	last.keepAgents = true // whoever takes the run up goes on with them
	if err := r.closeCalls(ctx, last, textStopped); err != nil {
		return err
	}
	// The next holder cannot know of a sleep that is not in the log, and would take it for running time.
	if err := r.noteSleep(ctx); err != nil {
		return err
	}
	if !errors.Is(err, ctx.Err()) {
		return fmt.Errorf("loop: %w: %w", ctx.Err(), err)
	}
	return err
}

// steps goes on until the run has ended, and then gives nil. With an endError it has to be ended.
func (r *Run) steps(ctx context.Context) error {
	for {
		if last := lastAnswer(r.entries); last.open > 0 {
			waits, err := r.signalWaits(ctx)
			switch {
			case err != nil:
				return err
			case last.body.Stop != log.StopTools:
				err = r.skipAll(ctx, last)
			case waits:
				if err := r.endAgents(ctx, last); err != nil {
					return err
				}
				err = r.closeCalls(ctx, last, textStopped)
			default:
				if out := r.wayOut(last.body); out >= 0 {
					if err := r.onlyOut(ctx, last, out); err != nil {
						return err
					}
					last = lastAnswer(r.entries)
				}
				err = r.runCalls(ctx, last)
			}
			if err != nil {
				return err
			}
		}
		if err := r.takeInputs(ctx); err != nil {
			return err
		}
		if err := r.takeItems(ctx); err != nil {
			return err
		}
		if r.Ended() != nil {
			return nil
		}
		if err := r.markOutside(ctx); err != nil {
			return err
		}
		if err := r.formEnd(); err != nil {
			return err
		}
		if err := r.next(); err != nil {
			if must := (*endError)(nil); !errors.As(err, &must) || must.cause != CauseDone {
				return err
			}
			if r.form != nil {
				if err := r.noForm(ctx); err != nil {
					return err
				}
				continue
			}
			if more, failed := r.beforeEnd(ctx); failed != nil {
				return failed
			} else if !more {
				return err
			}
			continue // a message may have come, and the limits are asked again
		}
		req, err := r.request(ctx)
		if err != nil {
			return err
		}
		if r.now.Window > 0 && tokens(req, r.entries) > r.room() {
			if err := r.compact(ctx); err != nil {
				return err
			}
			continue // a message may have come, and the limits are asked again
		}
		if err := r.ask(ctx, req); err != nil {
			return err
		}
	}
}

// next says whether the model is to be asked. If not, it says why the run ends.
func (r *Run) next() error {
	for _, e := range slices.Backward(r.entries) {
		switch body := e.Body.(type) {
		case *log.User:
			return r.mayAsk()
		case *log.Compact:
			if body.Reset {
				return r.mayAsk()
			}
		case *log.GoOn:
			if !body.NoAnswer {
				return r.mayAsk()
			}
		case *log.Signal:
			return &endError{CausePerson}
		case *log.Assistant:
			switch {
			case body.Stop == log.StopDone:
				return &endError{CauseDone}
			case body.Stop == log.StopRefused:
				return &endError{CauseModelRefused}
			case body.Stop == log.StopWindow:
				return &endError{CauseContextFull}
			case wasCut(body.Stop) && cuts(r.entries) > maxCut:
				return &endError{CauseCutOff}
			}
			return r.mayAsk()
		}
	}
	return errors.New("loop: the run has no message")
}

// takeItems writes the messages and signals that wait into the log. An item goes away only when its entry is kept. One
// that is in the log already was taken before a crash. One that nobody can read stays where it is and stops nothing.
//
// A signal ends the step in flight. After a stop the run ends, and only a message that comes later opens it again. After
// an interrupt the run goes on at once if a message has come with it, and ends if not.
func (r *Run) takeItems(ctx context.Context) error {
	if r.refused() && !r.person {
		return nil // nobody is there who could accept the older copy
	}
	items, err := r.cfg.Store.Items(ctx)
	if err != nil {
		return fmt.Errorf("loop: the inbox: %w", err)
	}
	if err := r.obeyStop(ctx); err != nil { // one that was taken before a crash
		return err
	}
	held := false
	for _, it := range items {
		if !r.taken(it.ID) {
			body, err := log.ParseItem(it)
			if err != nil {
				if !r.unreadable[it.ID] {
					r.unreadable[it.ID] = true
					r.cfg.Report("an item of the inbox cannot be read: " + err.Error())
				}
				continue
			}
			if _, ok := body.(*log.Model); ok && r.Ended() != nil {
				held = true // the end stays the last entry until a message opens the run
				continue
			}
			switch answer := body.(type) {
			case *log.Model:
				if err := r.change(ctx, answer); err != nil {
					return err
				}
				body = nil
			case *log.User:
				err = r.accept(ctx)
			case *log.Compact:
				err = r.accept(ctx)
				answer.From, answer.To = 2, uint64(len(r.entries))
				if answer.To < 2 { // nothing was said yet
					body = &log.User{Text: answer.Summary, Item: answer.Item}
				}
			case *log.Signal:
				if r.Ended() != nil {
					body = nil // there is nothing to stop
				}
			case *log.Answer:
				if r.Ended() != nil {
					body = nil // there is nothing to decide
				} else {
					body = r.judge(answer)
				}
			}
			if err == nil && body != nil {
				_, err = r.append(ctx, body)
			}
			if err != nil {
				return err
			}
		}
		if err := r.cfg.Store.DoneItem(ctx, it.ID); err != nil {
			return fmt.Errorf("loop: the inbox: %w", err)
		}
		if err := r.obeyStop(ctx); err != nil {
			return err
		}
	}
	if held && r.Ended() == nil {
		return r.takeItems(ctx)
	}
	return nil
}

// obeyStop ends the run if the newest thing that a person sent is a stop.
func (r *Run) obeyStop(ctx context.Context) error {
	for _, e := range slices.Backward(r.entries) {
		switch body := e.Body.(type) {
		case *log.End, *log.User:
			return nil
		case *log.Compact:
			if body.Reset {
				return nil
			}
		case *log.Signal:
			if body.Signal == log.SignalStop {
				return r.end(ctx, CausePerson, textEnded)
			}
		}
	}
	return nil
}

// request builds the next request.
func (r *Run) request(ctx context.Context) (*door.Request, error) {
	if lastForm(r.entries) != Fmt {
		if _, err := r.append(ctx, &log.Retry{Reason: "this program builds the requests in another form", Fmt: Fmt}); err != nil {
			return nil, err
		}
	}
	req, err := Messages(ctx, r.entries, r.cfg.Store)
	if err != nil {
		return nil, err
	}
	return req, ctx.Err()
}

// call asks the model. It gives an endError when the money of the run is at its end.
func (r *Run) call(ctx context.Context, req *door.Request, emit func(door.Event)) (*door.Answer, error) {
	a, err := r.door.Call(ctx, req, door.Options{Model: r.now.Model, MaxTokens: r.cfg.MaxTokens}, emit)
	if errors.Is(err, door.ErrNoCeiling) {
		return nil, &endError{CauseNoCeiling}
	}
	if refused := (*door.Error)(nil); errors.As(err, &refused) {
		switch refused.Ceiling() {
		case "":
		case "run":
			return nil, &endError{CauseCeiling}
		default:
			return nil, &endError{CauseCeilingShared}
		}
	}
	return a, err
}

// ask sends a request and keeps the answer.
func (r *Run) ask(ctx context.Context, req *door.Request) error {
	if err := r.beginAsk(ctx); err != nil {
		return err
	}
	a, err := r.call(ctx, req, r.cfg.Emit)
	if err != nil {
		return err
	}
	raw, err := r.cfg.Store.PutBlob(context.WithoutCancel(ctx), a.Raw)
	if err != nil {
		return fmt.Errorf("loop: the bytes of the answer: %w", err)
	}
	body := &log.Assistant{Raw: raw, Blocks: a.Blocks, Stop: a.Stop, Usage: a.Usage, CallID: a.CallID, ServedModel: a.ServedModel}
	_, err = r.append(ctx, body)
	return err
}

// skipAll closes the open calls of an answer that did not end with log.StopTools. None of them has started.
func (r *Run) skipAll(ctx context.Context, a lastCalls) error {
	text := textNotRun
	if wasCut(a.body.Stop) {
		text = textCutOff
	}
	return r.closeCalls(ctx, a, text)
}

func (r *Run) skip(ctx context.Context, ref log.CallRef, text string) error {
	_, err := r.append(ctx, &log.ToolEnd{For: &ref, Outcome: log.OutcomeSkipped, Text: text})
	return err
}

func (r *Run) deny(ctx context.Context, ref log.CallRef, text string) error {
	end := &log.ToolEnd{For: &ref, Outcome: log.OutcomeDenied}
	if err := r.setText(ctx, end, text); err != nil {
		return err
	}
	_, err := r.append(ctx, end)
	return err
}

// runCalls runs the calls of an answer in their order. Calls of the class read that stand next to each other run side by
// side. Every other call runs alone: what stands before it is over, and what stands behind it has not begun. So a call
// sees what the earlier ones did, whatever the machine does.
//
// The policy decides about each call when its turn comes, so a yes for the whole run holds for the calls behind it.
//
// A call that started before a crash runs again under its old name if it changes nothing or guards itself. Any other is
// unknown: nobody can tell a call that never ended from one whose end was not written.
func (r *Run) runCalls(ctx context.Context, a lastCalls) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, maxSideBySide)
	for i, b := range a.body.Blocks {
		ref := log.CallRef{Answer: a.seq, Block: i}
		if b.Type != log.BlockToolCall || a.closed[ref] {
			continue
		}
		t, known := r.tools[b.Tool]
		if _, begun := a.started[ref]; !begun && known && isObject(b.Args) {
			if ctx.Err() != nil {
				if ask, _, answer := r.question(ref); ask != nil && answer == nil {
					return ctx.Err() // only a signal or the end of the run closes an open question
				}
			} else {
				// A rule about files comes first, so nobody is asked about what is denied anyway.
				_, text := r.prepare(ctx, t, b.Args)
				if text == "" {
					var err error
					if text, err = r.permit(ctx, &wg, ref, b); err != nil {
						return err
					}
				}
				if text != "" {
					if err := r.deny(ctx, ref, text); err != nil {
						return err
					}
					continue
				}
			}
		}
		beside := known && t.isBeside()
		if beside {
			slots <- struct{}{}
		} else {
			wg.Wait()
		}
		if start, ok := a.started[ref]; ok {
			if ctx.Err() != nil || !r.mayGoOn(t, start.effect, b) {
				if t.effect == log.EffectOuter && ctx.Err() != nil {
					return ctx.Err() // it can go on
				}
				if err := r.closeOuter(ctx, start.seq, textStopped); err != nil {
					return err
				}
				if err := r.settle(ctx, t, start, b.Args); err != nil {
					return err
				}
				if beside {
					<-slots
				}
				continue
			}
			if t.effect == log.EffectOuter {
				if err := r.runOuter(ctx, t, start.seq, start.body, b.Args); err != nil {
					return err
				}
				continue
			}
			r.launch(ctx, &wg, slots, t, start.seq, start.body, b.Args)
			continue
		}
		// Only now, since the person may have stopped the run while this call waited for its turn.
		var text string
		switch {
		case ctx.Err() != nil:
			text = textStopped
		case !known:
			text = fmt.Sprintf(textNoTool, b.Tool)
		case !isObject(b.Args):
			text = textNoObject
		}
		if text != "" {
			if err := r.skip(ctx, ref, text); err != nil {
				return err
			}
			if beside {
				<-slots
			}
			continue
		}
		if err := r.mayCall(); err != nil {
			return err
		}
		seq, start, denied, err := r.begin(ctx, t, ref, b)
		if err != nil {
			return err
		}
		if denied != "" {
			if err := r.deny(ctx, ref, denied); err != nil {
				return err
			}
			if beside {
				<-slots
			}
			continue
		}
		if t.effect == log.EffectOuter {
			if err := r.runOuter(ctx, t, seq, start, b.Args); err != nil {
				return err
			}
			continue
		}
		r.launch(ctx, &wg, slots, t, seq, start, b.Args)
	}
	wg.Wait()
	if err := r.failure(); err != nil {
		return err
	}
	return ctx.Err()
}

// launch runs a call that only reads, or one of a subagent, beside the others on the slot that it holds, and any other
// call alone.
func (r *Run) launch(ctx context.Context, wg *sync.WaitGroup, slots chan struct{}, t knownTool, seq uint64, start *log.ToolStart, args string) {
	if !t.isBeside() {
		r.runCall(ctx, t, seq, start, args)
		return
	}
	wg.Go(func() {
		defer func() { <-slots }()
		r.runCall(ctx, t, seq, start, args)
	})
}

// begin writes that a call starts. denied is the text of a refusal, and then nothing was written.
func (r *Run) begin(ctx context.Context, t knownTool, ref log.CallRef, b log.Block) (seq uint64, start *log.ToolStart, denied string, err error) {
	// The tool looks once more: the calls before this one are over, and the person may have thought for long.
	plan, denied := r.prepare(ctx, t, b.Args)
	if denied != "" {
		return 0, nil, denied, nil
	}
	sum := sha256.Sum256([]byte(b.Args))
	start = &log.ToolStart{For: ref, Tool: b.Tool, Call: b.Call, Effect: t.effect, ArgsSHA256: hex.EncodeToString(sum[:]), After: plan.After}
	if ref.In != 0 {
		start.Args = b.Args
	}
	if plan.After != "" && plan.Had {
		if start.Before, err = r.cfg.Store.PutBlob(context.WithoutCancel(ctx), plan.Old); err != nil {
			return 0, nil, "", fmt.Errorf("loop: the old content: %w", err)
		}
	}
	e, err := r.append(ctx, start)
	return e.Seq, start, "", err
}

// prepare lets a tool look at a call before it begins. denied is the text of the refusal, if it gives one.
func (r *Run) prepare(ctx context.Context, t knownTool, args string) (plan tool.Plan, denied string) {
	p, ok := t.Tool.(tool.Preparer)
	if !ok {
		return tool.Plan{}, ""
	}
	defer func() {
		if p := recover(); p != nil {
			r.cfg.Report(fmt.Sprintf("the tool %s broke while it prepared a call: %v", t.Name(), p))
			plan, denied = tool.Plan{}, ""
		}
	}()
	plan, err := p.Prepare(ctx, tool.Call{Args: jsontext.Value(args).Clone(), Paths: r.cfg.Policy.Paths})
	if no := (*tool.Denied)(nil); errors.As(err, &no) {
		return tool.Plan{}, no.Text + " The call was not run."
	}
	if err != nil {
		return tool.Plan{}, ""
	}
	return plan, ""
}

// runCall runs a call whose start stands in the log and writes how it ended. A failure of the store stays with the run.
func (r *Run) runCall(ctx context.Context, t knownTool, seq uint64, start *log.ToolStart, args string) {
	if t.effect != log.EffectRead && r.cfg.Keeper.Note(context.WithoutCancel(ctx), r.id, seq) != nil {
		_, _ = r.append(ctx, &log.ToolEnd{Start: seq, Outcome: log.OutcomeError, Text: textNoNote})
		return
	}
	if isAgent(t.Tool) {
		r.runAgent(ctx, seq, args)
		return
	}
	outcome, result := r.try(ctx, t, r.callOf(seq, start, args))
	_ = r.over(ctx, seq, t.Name(), args, outcome, result)
}

func (r *Run) callOf(seq uint64, start *log.ToolStart, args string) tool.Call {
	return tool.Call{Name: fmt.Sprintf("%s/%d", r.id, seq), Args: jsontext.Value(args), Before: start.Before, After: start.After, Paths: r.cfg.Policy.Paths}
}

// over writes what a call came to.
func (r *Run) over(ctx context.Context, seq uint64, name, args string, outcome log.Outcome, result tool.Result) error {
	end := &log.ToolEnd{Start: seq, Outcome: outcome}
	// The mark comes first, so no crash leaves the result without it.
	if result.Outside {
		if err := r.mark(ctx, seq, name); err != nil {
			return err
		}
	}
	if err := r.afterTool(ctx, end, fmt.Sprintf("%s/%d", r.id, seq), name, args, result.Text); err != nil {
		r.fail(err)
		return err
	}
	_, err := r.append(ctx, end)
	return err
}

// settle closes a call that began before the program stopped and that does not run again. If its tool can tell what
// became of it, the model reads that.
func (r *Run) settle(ctx context.Context, t knownTool, start startedCall, args string) error {
	teller, ok := t.Tool.(tool.Recoverer)
	if !ok || t.effect != start.effect || ctx.Err() != nil {
		return r.lose(ctx, start)
	}
	how, result := tell(ctx, teller, r.callOf(start.seq, start.body, args))
	switch how {
	case cameBack:
		return r.over(ctx, start.seq, t.Name(), args, log.OutcomeOK, result)
	case hasFailed:
		return r.over(ctx, start.seq, t.Name(), args, log.OutcomeError, result)
	}
	return r.lose(ctx, start)
}

// try runs a call and says how it ended. A call that was lost is tried once more if it changes nothing or guards itself.
// Lost again, a call that changes something is unknown and never an error: after an error the model would call again
// under a new name, and the guard would not see that it is the same step.
func (r *Run) try(ctx context.Context, t knownTool, call tool.Call) (log.Outcome, tool.Result) {
	if ctx.Err() != nil {
		return log.OutcomeInterrupted, tool.Result{Text: textStopped}
	}
	for again := false; ; again = true {
		how, result := runTool(ctx, t, call)
		if how == wasLost {
			r.cfg.Report(fmt.Sprintf("call %s of the tool %s was lost: %s", call.Name, t.Name(), result.Text))
		}
		switch {
		case how == cameBack:
			return log.OutcomeOK, result
		case how == hasFailed:
			return log.OutcomeError, result
		case ctx.Err() != nil && t.effect == log.EffectRead:
			return log.OutcomeInterrupted, tool.Result{Text: textCutShort}
		case ctx.Err() != nil:
			return log.OutcomeUnknown, tool.Result{Text: textUnknown}
		case t.effect != log.EffectOnce && !again:
		case t.effect == log.EffectRead:
			return log.OutcomeError, tool.Result{Text: textLostRead}
		default:
			return log.OutcomeUnknown, tool.Result{Text: textUnknown}
		}
	}
}

// how says how one try went.
type how int

const (
	wasLost how = iota // the zero value, so that whatever is forgotten here counts as lost
	cameBack
	hasFailed
)

// runTool makes one try. A tool that panics is lost like one whose line was cut: the run goes on, and the other calls
// come to their end. An error that is both Unknown and Failed is Unknown, since one step may have acted before another
// failed.
func runTool(ctx context.Context, t tool.Tool, call tool.Call) (how, tool.Result) {
	return guard(ctx, t.Run, call)
}

func tell(ctx context.Context, t tool.Recoverer, call tool.Call) (how, tool.Result) {
	return guard(ctx, t.Recover, call)
}

func guard(ctx context.Context, do func(context.Context, tool.Call) (tool.Result, error), call tool.Call) (h how, result tool.Result) {
	defer func() {
		if p := recover(); p != nil {
			h, result = wasLost, tool.Result{Text: fmt.Sprintf("the tool broke: %v", p)}
		}
	}()
	call.Args = call.Args.Clone() // a tool may write into them, and a second try needs them whole
	result, err := do(ctx, call)
	if err == nil {
		return cameBack, result
	}
	var unknown *tool.Unknown
	var failed *tool.Failed
	if !errors.As(err, &unknown) && errors.As(err, &failed) && failed != nil {
		return hasFailed, tool.Result{Text: failed.Text, Outside: result.Outside}
	}
	return wasLost, tool.Result{Text: fmt.Sprint(err)}
}

const (
	// maxText is how long a result may be in an entry. It stays in every later request.
	maxText = 16 << 10
	// cutHead and cutTail are how much of the two ends of a longer result stays.
	cutHead = 4 << 10
	cutTail = 2 << 10
)

// setText gives an entry the text of a result. One that is too long lies in a blob, and both its ends stay.
func (r *Run) setText(ctx context.Context, end *log.ToolEnd, text string) error {
	if len(text) <= maxText {
		end.Text = strings.ToValidUTF8(text, "\ufffd")
		return nil
	}
	blob, err := r.cfg.Store.PutBlob(context.WithoutCancel(ctx), []byte(text))
	if err != nil {
		return fmt.Errorf("loop: a result: %w", err)
	}
	head := strings.ToValidUTF8(text[:cutHead], "\ufffd")
	end.Text = head + strings.ToValidUTF8(text[len(text)-cutTail:], "\ufffd")
	end.Cut = &log.Cut{Blob: blob, Size: int64(len(text)), Head: len(head)}
	return nil
}

func isObject(s string) bool {
	v := jsontext.Value(s)
	return v.IsValid() && v.Kind() == '{'
}
