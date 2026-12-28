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

// ErrIdle says that the run has nothing to do: no message has come since its last answer or its end.
var ErrIdle = errors.New("loop: no message waits")

// Turn asks the model and runs its calls until an answer has none to run, and gives the cause for which that answer
// ended. Only log.StopDone means that the model has finished. Calls that a crash left open come first. Messages that wait
// are taken before each question, never between a question and its answer. When the context ends, every call that is
// open is closed first.
func (r *Run) Turn(ctx context.Context) (log.Stop, error) {
	for {
		awake, cancel := context.WithCancelCause(ctx)
		r.watch(awake, cancel)
		stop, err := r.turn(awake)
		var slept *sleptError
		frozen := errors.As(context.Cause(awake), &slept)
		cancel(nil)
		if err == nil || !frozen || errors.Is(err, ErrIdle) || ctx.Err() != nil || r.failure() != nil {
			return stop, err
		}
		if r.Ended() != nil {
			continue // nothing was in flight, and the end must stay the last entry until a message opens the run
		}
		// Whoever was on the other side of a call has given up long ago. The calls are closed, and the run goes on.
		if _, err := r.append(ctx, &log.Resume{Program: r.cfg.Program, Open: open(r.entries), Slept: slept.seconds}); err != nil {
			return "", err
		}
	}
}

func (r *Run) turn(ctx context.Context) (log.Stop, error) {
	for {
		if last := lastAnswer(r.entries); last.open > 0 {
			if stop := last.body.Stop; stop != log.StopTools {
				return stop, r.skipAll(ctx, last)
			}
			if err := r.runCalls(ctx, last); err != nil {
				return "", err
			}
		}
		if err := r.takeItems(ctx); err != nil {
			return "", err
		}
		if r.idle() {
			return "", ErrIdle
		}
		stop, err := r.ask(ctx)
		if err != nil {
			return "", err
		}
		if last := lastAnswer(r.entries); stop != log.StopTools {
			return stop, r.skipAll(ctx, last)
		}
	}
}

// idle says whether nothing has come since the last answer or the end that the model has not seen.
func (r *Run) idle() bool {
	for _, e := range slices.Backward(r.entries) {
		switch body := e.Body.(type) {
		case *log.User:
			return false
		case *log.Assistant:
			return body.Stop != log.StopTools
		case *log.End:
			return true
		}
	}
	return true
}

// takeItems writes the messages that wait into the log. An item goes away only when its entry is kept. One that is in
// the log already was taken before a crash. One that nobody can read stays where it is and stops nothing.
func (r *Run) takeItems(ctx context.Context) error {
	if r.refused() && !r.person {
		return nil // nobody is there who could accept the older copy
	}
	items, err := r.cfg.Store.Items(ctx)
	if err != nil {
		return fmt.Errorf("loop: the inbox: %w", err)
	}
	for _, it := range items {
		if !r.items[it.ID] {
			body, err := log.ParseItem(it)
			if err != nil {
				if !r.unreadable[it.ID] {
					r.unreadable[it.ID] = true
					r.cfg.Report("an item of the inbox cannot be read: " + err.Error())
				}
				continue
			}
			user, ok := body.(*log.User)
			if !ok {
				continue // answers and signals have their own readers
			}
			if err := r.accept(ctx); err != nil {
				return err
			}
			if _, err := r.append(ctx, user); err != nil {
				return err
			}
		}
		if err := r.cfg.Store.DoneItem(ctx, it.ID); err != nil {
			return fmt.Errorf("loop: the inbox: %w", err)
		}
	}
	return nil
}

// ask sends the next request and keeps the answer. It gives the cause for which the answer ended.
func (r *Run) ask(ctx context.Context) (log.Stop, error) {
	if lastForm(r.entries) != Fmt {
		if _, err := r.append(ctx, &log.Retry{Reason: "this program builds the requests in another form", Fmt: Fmt}); err != nil {
			return "", err
		}
	}
	req, err := Messages(ctx, r.entries, r.cfg.Store)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, err := r.append(ctx, &log.ModelStart{Call: r.calls + 1}); err != nil {
		return "", err
	}
	a, err := r.cfg.Door.Call(ctx, req, door.Options{Model: r.model, MaxTokens: r.cfg.MaxTokens}, r.cfg.Emit)
	if err != nil {
		return "", err
	}
	raw, err := r.cfg.Store.PutBlob(context.WithoutCancel(ctx), a.Raw)
	if err != nil {
		return "", fmt.Errorf("loop: the bytes of the answer: %w", err)
	}
	body := &log.Assistant{Raw: raw, Blocks: a.Blocks, Stop: a.Stop, Usage: a.Usage, CallID: a.CallID, ServedModel: a.ServedModel}
	_, err = r.append(ctx, body)
	return a.Stop, err
}

// skipAll closes the open calls of an answer that did not end with log.StopTools. None of them has started.
func (r *Run) skipAll(ctx context.Context, a lastCalls) error {
	text := textNotRun
	if a.body.Stop == log.StopLength || a.body.Stop == log.StopInvalid {
		text = textCutOff
	}
	return r.closeCalls(ctx, a, text)
}

func (r *Run) skip(ctx context.Context, ref log.CallRef, text string) error {
	_, err := r.append(ctx, &log.ToolEnd{For: &ref, Outcome: log.OutcomeSkipped, Text: text})
	return err
}

// runCalls runs the calls of an answer in their order. Calls of the class read that stand next to each other run side by
// side. Every other call runs alone: what stands before it is over, and what stands behind it has not begun. So a call
// sees what the earlier ones did, whatever the machine does.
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
		read := t.effect == log.EffectRead
		if read {
			slots <- struct{}{}
		} else {
			wg.Wait()
		}
		if start, ok := a.started[ref]; ok {
			if ctx.Err() != nil || t.effect != start.effect || t.effect == log.EffectOnce {
				if err := r.lose(ctx, start); err != nil {
					return err
				}
				if read {
					<-slots
				}
				continue
			}
			r.launch(ctx, &wg, slots, t, start.seq, b.Args)
			continue
		}
		// Only now, since the person may have stopped the run while this call waited for its turn.
		var text string
		switch {
		case ctx.Err() != nil:
			text = textStopped
		case !known:
			text = fmt.Sprintf("There is no tool with the name %.80q.", b.Tool)
		case !isObject(b.Args):
			text = textNoObject
		}
		if text != "" {
			if err := r.skip(ctx, ref, text); err != nil {
				return err
			}
			if read {
				<-slots
			}
			continue
		}
		sum := sha256.Sum256([]byte(b.Args))
		start, err := r.append(ctx, &log.ToolStart{For: ref, Tool: b.Tool, Call: b.Call, Effect: t.effect, ArgsSHA256: hex.EncodeToString(sum[:])})
		if err != nil {
			return err
		}
		r.launch(ctx, &wg, slots, t, start.Seq, b.Args)
	}
	wg.Wait()
	if err := r.failure(); err != nil {
		return err
	}
	return ctx.Err()
}

// launch runs a call of the class read beside the others, on the slot that it holds, and any other call alone.
func (r *Run) launch(ctx context.Context, wg *sync.WaitGroup, slots chan struct{}, t knownTool, start uint64, args string) {
	if t.effect != log.EffectRead {
		r.runCall(ctx, t, start, args)
		return
	}
	wg.Go(func() {
		defer func() { <-slots }()
		r.runCall(ctx, t, start, args)
	})
}

// runCall runs a call whose start stands in the log and writes how it ended. A failure of the store stays with the run.
func (r *Run) runCall(ctx context.Context, t knownTool, start uint64, args string) {
	end := &log.ToolEnd{Start: start}
	if t.effect != log.EffectRead && r.cfg.Keeper.Note(context.WithoutCancel(ctx), r.id, start) != nil {
		end.Outcome, end.Text = log.OutcomeError, textNoNote
	} else {
		var text string
		end.Outcome, text = r.try(ctx, t, tool.Call{Name: fmt.Sprintf("%s/%d", r.id, start), Args: jsontext.Value(args)})
		if err := r.setText(ctx, end, text); err != nil {
			r.fail(err)
			return
		}
	}
	_, _ = r.append(ctx, end)
}

// try runs a call and says how it ended. A call that was lost is tried once more if it changes nothing or guards itself.
// Lost again, a call that changes something is unknown and never an error: after an error the model would call again
// under a new name, and the guard would not see that it is the same step.
func (r *Run) try(ctx context.Context, t knownTool, call tool.Call) (log.Outcome, string) {
	if ctx.Err() != nil {
		return log.OutcomeInterrupted, textStopped
	}
	for again := false; ; again = true {
		how, text := runTool(ctx, t, call)
		if how == wasLost {
			r.cfg.Report(fmt.Sprintf("call %s of the tool %s was lost: %s", call.Name, t.Name(), text))
		}
		switch {
		case how == cameBack:
			return log.OutcomeOK, text
		case how == hasFailed:
			return log.OutcomeError, text
		case ctx.Err() != nil && t.effect == log.EffectRead:
			return log.OutcomeInterrupted, textCutShort
		case ctx.Err() != nil:
			return log.OutcomeUnknown, textUnknown
		case t.effect != log.EffectOnce && !again:
		case t.effect == log.EffectRead:
			return log.OutcomeError, textLostRead
		default:
			return log.OutcomeUnknown, textUnknown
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
func runTool(ctx context.Context, t tool.Tool, call tool.Call) (h how, text string) {
	defer func() {
		if p := recover(); p != nil {
			h, text = wasLost, fmt.Sprintf("the tool broke: %v", p)
		}
	}()
	call.Args = call.Args.Clone() // a tool may write into them, and a second try needs them whole
	result, err := t.Run(ctx, call)
	if err == nil {
		return cameBack, result.Text
	}
	var unknown *tool.Unknown
	var failed *tool.Failed
	if !errors.As(err, &unknown) && errors.As(err, &failed) && failed != nil {
		return hasFailed, failed.Text
	}
	return wasLost, fmt.Sprint(err)
}

const (
	// maxText is how long a result may be in an entry. As with log.MaxItem, every byte of it may have to be escaped.
	maxText = log.MaxItem
	// keptOfCut is how much of each end of a longer result stays.
	keptOfCut = 3 << 10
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
	head := strings.ToValidUTF8(text[:keptOfCut], "\ufffd")
	end.Text = head + strings.ToValidUTF8(text[len(text)-keptOfCut:], "\ufffd")
	end.Cut = &log.Cut{Blob: blob, Size: int64(len(text)), Head: len(head)}
	return nil
}

func isObject(s string) bool {
	v := jsontext.Value(s)
	return v.IsValid() && v.Kind() == '{'
}
