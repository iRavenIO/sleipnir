package loop

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

// Points are the places at which the program that holds a run has a say of its own. Each one may be nil, and then
// nobody is asked there. A point can only be stricter than the policy, and never looser.
//
// A point has to come back when its context ends, which is after PointTimeout at the latest. An error and a panic count
// as no answer. BeforeTool and AfterTool may be called from several goroutines. After a crash a point may be asked again
// about the same thing.
type Points struct {
	BeforeTool BeforeTool
	AfterTool  AfterTool
	BeforeEnd  BeforeEnd
}

// BeforeTool is asked about each call that the policy does not deny, before a person is asked. No answer is a Deny.
type BeforeTool interface {
	BeforeTool(ctx context.Context, tool string, args jsontext.Value) (say Say, reason string, err error)
}

// AfterTool may put another text in the place of a result before anything of it is written. It cannot change how the
// call ended. Without an answer the result is withheld.
type AfterTool interface {
	AfterTool(ctx context.Context, r PointResult) (text string, replace bool, err error)
}

// BeforeEnd is asked when the model has finished. With a message the run goes on, and the model reads it. That happens
// MaxGoOn times at most for each message of the person. No answer is no message.
type BeforeEnd interface {
	BeforeEnd(ctx context.Context, answer string) (message string, err error)
}

// Say is what BeforeTool says about a call.
type Say string

const (
	SayGo   Say = "go"  // the policy decides alone
	SayAsk  Say = "ask" // the person is asked, also if the policy allows the call or a yes stands for the whole run
	SayDeny Say = "deny"
)

// PointResult is the result of a call. Call is its name, as in tool.Call.
type PointResult struct {
	Call    string
	Tool    string
	Args    jsontext.Value
	Outcome log.Outcome // log.OutcomeOK or log.OutcomeError
	Text    string
}

const (
	// PointTimeout is how long a point may take.
	PointTimeout = 30 * time.Second
	// MaxGoOn is how often BeforeEnd can let a run go on for one message of the person.
	MaxGoOn = 3
)

const (
	textPointNo      = "The program that started this run does not allow this call. It was not run."
	textPointSilent  = "The program that started this run has to agree to this call and gave no answer. It was not run."
	textNotPassed    = "This result was withheld, because the program that started this run gave no answer about it. The call itself is over, with the outcome that stands here."
	touchPoint       = "The program that started this run wants a yes for this call."
	goOnHead         = "[This message comes from the program that started this run and not from the person. The work is not over yet.]"
	pointBeforeTool  = "before_tool"
	pointAfterTool   = "after_tool"
	pointBeforeAnEnd = "before_end"
)

// atPoint asks at a point. If nobody answers in time, the error says so. Only the end of ctx itself gives its error.
func (r *Run) atPoint(ctx context.Context, name string, ask func(context.Context) error) (err error) {
	limited, cancel := context.WithTimeoutCause(ctx, PointTimeout, errors.New("no answer came in time"))
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the point broke: %v", p)
		}
		if err != nil && ctx.Err() == nil {
			r.cfg.Report(fmt.Sprintf("the point %s gave no answer: %s", name, err))
		}
	}()
	if err := ask(limited); err != nil {
		return err
	}
	return context.Cause(limited)
}

// beforeTool gives what the point says about a call: the text of a denial, or what the person reads before the question
// that it wants.
func (r *Run) beforeTool(ctx context.Context, name, args string) (denied, touch string, err error) {
	if r.cfg.Points.BeforeTool == nil {
		return "", "", nil
	}
	var say Say
	var reason string
	err = r.atPoint(ctx, pointBeforeTool, func(ctx context.Context) (err error) {
		say, reason, err = r.cfg.Points.BeforeTool.BeforeTool(ctx, name, jsontext.Value(args).Clone())
		if err == nil && say != SayGo && say != SayAsk && say != SayDeny {
			err = fmt.Errorf("%.40q is no answer", string(say))
		}
		return err
	})
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	because := ""
	if reason = strings.TrimSpace(strings.ToValidUTF8(reason, "\ufffd")); reason != "" {
		because = " It says: " + reason
	}
	switch {
	case err != nil:
		return textPointSilent, "", nil
	case say == SayDeny:
		return textPointNo + because, "", nil
	case say == SayAsk:
		return "", touchPoint + because + "\n", nil
	}
	return "", "", nil
}

// afterTool puts the text of a result into the end of its call, as the point wants it.
func (r *Run) afterTool(ctx context.Context, end *log.ToolEnd, name, tool, args, text string) error {
	if r.cfg.Points.AfterTool != nil && (end.Outcome == log.OutcomeOK || end.Outcome == log.OutcomeError) {
		other, replace := "", false
		err := r.atPoint(ctx, pointAfterTool, func(ctx context.Context) (err error) {
			other, replace, err = r.cfg.Points.AfterTool.AfterTool(ctx, PointResult{
				Call: name, Tool: tool, Args: jsontext.Value(args).Clone(), Outcome: end.Outcome, Text: text,
			})
			return err
		})
		switch {
		case err != nil:
			text, end.Changed = textNotPassed, log.ChangedWithheld
		case replace:
			text, end.Changed = other, log.ChangedReplaced
		}
	}
	return r.setText(ctx, end, text)
}

// beforeEnd says whether a run that has finished goes on after all, and then its message stands in the log.
func (r *Run) beforeEnd(ctx context.Context) (bool, error) {
	if r.cfg.Points.BeforeEnd == nil || wentOn(r.entries) >= MaxGoOn {
		return false, nil
	}
	var said []string
	for _, b := range lastAnswer(r.entries).body.Blocks {
		if b.Type == log.BlockText {
			said = append(said, b.Text)
		}
	}
	message := ""
	err := r.atPoint(ctx, pointBeforeAnEnd, func(ctx context.Context) (err error) {
		message, err = r.cfg.Points.BeforeEnd.BeforeEnd(ctx, strings.Join(said, "\n"))
		return err
	})
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if message = strings.ToValidUTF8(message, "\ufffd"); err != nil {
		_, err := r.append(ctx, &log.GoOn{NoAnswer: true})
		return false, err
	}
	if isBlank(message) {
		return false, nil
	}
	_, err = r.append(ctx, &log.GoOn{Text: message})
	return err == nil, err
}

// wentOn counts how often a point has let the run go on since the newest message of the person.
func wentOn(entries []log.Entry) int {
	n := 0
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.User:
			n = 0
		case *log.Compact:
			if body.Reset {
				n = 0
			}
		case *log.GoOn:
			if !body.NoAnswer {
				n++
			}
		}
	}
	return n
}
