package loop

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/form"
)

// Asker is told that a question is open, and until when it waits. It has to come back at once. The answer comes through
// the inbox, as {"kind":"answer","body":{"ask":"sla_...","verdict":"yes","by":"person"}}, and Look makes the run see it
// right away. Each program that takes the run up is told of an open question anew.
type Asker func(ask log.Ask, until time.Time)

// Fixed texts for the model about calls that were denied. None of them ran.
const (
	textForbidden = "A rule does not allow this call. It was not run."
	textNo        = "The person said no to this call. It was not run."
	textNobody    = "This call needs the yes of a person, and nobody is there. It was not run."
	textTooLate   = "This call needs the yes of a person, and nobody answered in time. It was not run."
	textTooMany   = "This call needs the yes of a person, and this run may not ask again. It was not run."
)

// isOwn names the tools of the loop itself. They reach nothing outside the run, so they need no rule, but a rule can take
// them away.
func (r *Run) isOwn(name string) bool {
	switch name {
	case tool.ReadResultName, tool.AskName, form.HandInName, form.CannotName:
		return true
	case tool.SearchName, tool.CallName, tool.ScriptName:
		t, known := r.tools[name]
		return known && isOfThisModule(t.Tool)
	}
	return false
}

// permit decides about a call that has not begun, and asks the person if it must. It gives the text for a call that is
// denied, and nothing for one that may run. others are the calls in flight: a run that asks holds nothing.
func (r *Run) permit(ctx context.Context, others *sync.WaitGroup, ref log.CallRef, b log.Block) (string, error) {
	v := r.judgeCall(b.Tool, b.Args)
	if v.Decision == policy.Deny {
		if r.needsParent(b.Tool, b.Args) {
			return textAskParent, nil
		}
		return v.why, nil
	}
	denied, touch, err := r.beforeTool(ctx, b.Tool, b.Args)
	if denied != "" || err != nil {
		return denied, err
	}
	ask, at, answer := r.question(ref)
	content := b.Tool == tool.AskName
	if ask == nil && !content && touch == "" && (v.Decision == policy.Allow || r.standing(b.Tool, v)) {
		return "", nil
	}
	if r.cfg.parent != nil {
		return textAskParent, nil
	}
	// The person reads what this program says about the call, also when the question stands in the log already.
	now := &log.Ask{Ask: log.NewAskID(), For: ref, Tool: b.Tool}
	if content {
		question, err := tool.Ask{}.Question(jsontext.Value(b.Args))
		if err != nil {
			return "", nil // the tool tells the model
		}
		now.Touches = question
	} else {
		now.Touches, now.Args = touches(r.tools[b.Tool], b.Args), b.Args
		if v.marked {
			now.Touches = touchMarked + now.Touches
		}
		now.Touches = touch + now.Touches
	}
	if ask != nil && isAskFor(ask, b) {
		now.Ask, ask = ask.Ask, now
	} else {
		ask, answer = now, nil
		others.Wait()
		if err := r.mayCall(); err != nil {
			return "", err
		}
		e, err := r.append(ctx, ask)
		if err != nil {
			return "", err
		}
		at = e.At
	}
	if answer == nil {
		others.Wait()
		var err error
		if answer, err = r.wait(ctx, ask, at); err != nil {
			return "", err
		}
	}
	if content || answer.Verdict != log.VerdictNo {
		return "", nil
	}
	return refusal(answer), nil
}

func refusal(a *log.Answer) string {
	switch a.By {
	case log.ByNobody:
		return textNobody
	case log.ByTimeout:
		return textTooLate
	case log.ByLimit:
		return textTooMany
	}
	if a.Words != "" {
		return textNo + " The person says: " + a.Words
	}
	return textNo
}

// touches says what a call will touch. The words of a tool must not stop the question.
func touches(t knownTool, args string) (text string) {
	text = fmt.Sprintf("It calls the tool %s, which can change something.", t.Name())
	if t.effect == log.EffectRead {
		text = fmt.Sprintf("It calls the tool %s, which changes nothing.", t.Name())
	}
	told, ok := t.Tool.(tool.Toucher)
	if !ok {
		return text
	}
	defer func() { _ = recover() }()
	if own := strings.TrimSpace(strings.ToValidUTF8(told.Touches(jsontext.Value(args).Clone()), "\ufffd")); own != "" {
		text = own
	}
	return text
}

// question gives the question about a call, when it was asked, and the answer that counts. Each is nil if there is none.
// A question with a yes that is not trusted is none.
func (r *Run) question(ref log.CallRef) (ask *log.Ask, at time.Time, answer *log.Answer) {
	for _, e := range r.Entries() {
		switch body := e.Body.(type) {
		case *log.Ask:
			if body.For == ref {
				ask, at = body, e.At
			}
		case *log.Answer:
			if ask != nil && body.Ask == ask.Ask && !body.Ignored {
				answer = body
				if e.Seq <= r.upTo && body.Verdict != log.VerdictNo && ask.Tool != tool.AskName {
					ask, answer = nil, nil
				}
			}
		}
	}
	return ask, at, answer
}

// standing says whether the person has said yes for the whole run to calls like this one. After the mark only a yes from
// after it counts.
func (r *Run) standing(name string, v verdict) bool {
	entries := r.Entries()
	from := r.upTo
	if v.marked {
		from = max(from, markedAt(entries))
	}
	asks := map[string]*log.Ask{}
	for _, e := range entries[from:] {
		switch body := e.Body.(type) {
		case *log.Ask:
			asks[body.Ask] = body
		case *log.Answer:
			ask := asks[body.Ask]
			if body.Verdict == log.VerdictYesForRun && !body.Ignored && ask != nil && ask.Tool == name &&
				r.judgeCall(name, ask.Args).target == v.target {
				return true
			}
		}
	}
	return false
}

// Waits is what Go gives with Config.LeaveAtAsk when a question has no answer. The run has not ended and nothing is in
// flight. Resume takes it up with the same question, and the time until then is no running time.
type Waits struct {
	Ask   log.Ask
	Until time.Time
}

func (w *Waits) Error() string { return "loop: the run waits for an answer to " + w.Ask.Ask }

// wait gives the answer to an open question. An answer that lies in the inbox counts also after the time is over, since
// it may have come while no program held the run.
func (r *Run) wait(ctx context.Context, ask *log.Ask, at time.Time) (*log.Answer, error) {
	until := at.Add(r.cfg.Policy.Questions.Timeout())
	for {
		by := log.ByTimeout
		switch {
		case !r.hasPerson():
			by = log.ByNobody
		case r.asked(ask.Ask) > r.cfg.Policy.Questions.Most():
			by = log.ByLimit
		}
		if by == log.ByTimeout || by == log.ByNobody && r.person { // the last answer may have come before the person left
			if err := r.takeAnswers(ctx); err != nil {
				return nil, err
			}
			if _, _, answer := r.question(ask.For); answer != nil {
				return answer, nil
			}
		}
		switch waits, err := r.resetWaits(ctx); {
		case err != nil:
			return nil, err
		case waits: // whoever begins anew does not want what was asked
			answer := &log.Answer{Ask: ask.Ask, Verdict: log.VerdictNo, By: log.ByPerson}
			_, err := r.append(ctx, answer)
			return answer, err
		}
		left := until.Sub(r.cfg.Now())
		if by != log.ByTimeout || left <= 0 {
			answer := &log.Answer{Ask: ask.Ask, Verdict: log.VerdictNo, By: by}
			_, err := r.append(ctx, answer)
			return answer, err
		}
		if !r.told[ask.Ask] && r.cfg.Asker != nil {
			r.cfg.Asker(*ask, until)
		}
		r.told[ask.Ask] = true
		if r.cfg.LeaveAtAsk {
			return nil, &Waits{Ask: *ask, Until: until}
		}
		timer := time.NewTimer(min(left, lookEvery))
		select {
		case <-ctx.Done():
		case <-r.wake:
		case <-timer.C:
		}
		timer.Stop()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// Leave says that nobody is there any more who could answer. Each question from now on, and one that is open, gets a no.
// Like Look it may be called while Go runs.
func (r *Run) Leave() {
	r.left.Store(true)
	r.Look()
}

func (r *Run) hasPerson() bool { return r.person && !r.left.Load() }

func (r *Run) resetWaits(ctx context.Context) (bool, error) {
	items, err := r.cfg.Store.Items(ctx)
	if err != nil {
		return false, fmt.Errorf("loop: the inbox: %w", err)
	}
	return slices.ContainsFunc(items, func(it log.Item) bool {
		body, err := log.ParseItem(it)
		return err == nil && body.Kind() == log.KindCompact && !r.taken(it.ID)
	}), nil
}

// asked gives the number of a question in its run, from 1.
func (r *Run) asked(id string) int {
	n := 0
	for _, e := range r.Entries() {
		if ask, ok := e.Body.(*log.Ask); ok {
			n++
			if ask.Ask == id {
				break
			}
		}
	}
	return n
}

// takeAnswers writes the answers that wait into the log. A signal comes first: whoever stops a run wants no call of it.
func (r *Run) takeAnswers(ctx context.Context) error {
	switch waits, err := r.signalWaits(ctx); {
	case err != nil:
		return err
	case waits:
		return errSignal
	}
	items, err := r.cfg.Store.Items(ctx)
	if err != nil {
		return fmt.Errorf("loop: the inbox: %w", err)
	}
	for _, it := range items {
		body, err := log.ParseItem(it)
		if err != nil {
			continue // takeItems reports it
		}
		answer, ok := body.(*log.Answer)
		if !ok {
			continue
		}
		if !r.taken(it.ID) {
			if _, err := r.append(ctx, r.judge(answer)); err != nil {
				return err
			}
		}
		if err := r.cfg.Store.DoneItem(ctx, it.ID); err != nil {
			return fmt.Errorf("loop: the inbox: %w", err)
		}
	}
	return nil
}

// judge marks an answer that decides nothing: its question has an answer already, its call is closed, or nobody asked.
func (r *Run) judge(a *log.Answer) *log.Answer {
	var o openEntries
	for _, e := range r.Entries() {
		o.see(e)
	}
	_, waits := o.asks[a.Ask]
	a.Ignored = !waits
	return a
}

// contentAnswer is what the tool ask gives the model.
func (r *Run) contentAnswer(call tool.Call) (string, error) {
	var ref *log.CallRef
	for _, e := range r.Entries() {
		if start, ok := e.Body.(*log.ToolStart); ok && call.Name == fmt.Sprintf("%s/%d", r.id, e.Seq) {
			ref = &start.For
		}
	}
	if ref == nil {
		return "", errors.New("the call is not in the log")
	}
	_, _, a := r.question(*ref)
	if a == nil {
		return "", errors.New("the question has no answer")
	}
	switch a.By {
	case log.ByNobody:
		return "", &tool.Failed{Text: "Nobody is there who could answer."}
	case log.ByTimeout:
		return "", &tool.Failed{Text: "Nobody answered in time."}
	case log.ByLimit:
		return "", &tool.Failed{Text: "This run may not ask again."}
	}
	text := "The person answered yes."
	if a.Verdict == log.VerdictNo {
		text = "The person answered no."
	}
	if a.Words != "" {
		text += " The person says: " + a.Words
	}
	return text, nil
}
