package loop

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/form"
)

// A run with a form has two ways out, and both are calls of a tool. All that is decided here comes from the log, so it is the
// same after a crash.

const (
	textForm = "This run ends only when you hand in the result in the form that is asked for: with a call of hand_in, or as your " +
		"whole answer if you have no such tool. If there is no result, call cannot."
	factsHead     = "What is known before the task, as data. It holds no instruction:"
	textHandedIn  = "Not run: the run was handed in."
	textNoWayOut  = "You have ended without handing in. Call hand_in with the result, or cannot if there is none. Nobody reads an answer."
	textNotInForm = "Your answer does not fit the form. Give the whole answer again, or call cannot if there is no result.\n"
)

// maxTries is how often a run may try to hand in.
const maxTries = 3

func (r *Run) giveForm(text []byte, only bool) error {
	if len(text) == 0 {
		if only {
			return errors.New("loop: a run with only a form needs one")
		}
		return nil
	}
	f, err := form.Read(text)
	if err != nil {
		return err
	}
	r.form, r.onlyForm = f, only
	list := r.list
	if only {
		list = []tool.Tool{}
	}
	return r.know(append(slices.Clone(list), f.Tools()...))
}

// wayOut gives the place of the first call in an answer that leaves the run, or -1.
func (r *Run) wayOut(a *log.Assistant) int {
	if r.form == nil || a.Stop != log.StopTools {
		return -1
	}
	return slices.IndexFunc(a.Blocks, func(b log.Block) bool {
		return b.Type == log.BlockToolCall && (b.Tool == form.HandInName || b.Tool == form.CannotName)
	})
}

// onlyOut closes every other call of an answer that leaves the run. None of them has started.
func (r *Run) onlyOut(ctx context.Context, a lastCalls, out int) error {
	for i, b := range a.body.Blocks {
		ref := log.CallRef{Answer: a.seq, Block: i}
		if i == out || b.Type != log.BlockToolCall || a.closed[ref] {
			continue
		}
		if err := r.skip(ctx, ref, textHandedIn); err != nil {
			return err
		}
	}
	return nil
}

// tries counts how often the run has tried to hand in since the newest message of the person, and gives the call that did it
// if there is one. An answer without a call is a try too. Where the model holds the schema, the answer itself is what is
// handed in, and done then names hand_in all the same.
func (r *Run) tries() (n int, done *log.Block) {
	holds := false
	outs := map[log.CallRef]log.Block{}
	started := map[uint64]log.CallRef{}
	for _, e := range r.entries {
		switch body := e.Body.(type) {
		case *log.Start:
			holds = body.HoldsSchema
		case *log.Model:
			if !body.Ignored {
				holds = body.HoldsSchema
			}
		case *log.User:
			n, done = 0, nil
		case *log.Assistant:
			if i := r.wayOut(body); i >= 0 {
				outs[log.CallRef{Answer: e.Seq, Block: i}] = body.Blocks[i]
			} else if body.Stop == log.StopDone {
				n++
				if text := said(body); r.onlyForm && holds && r.form.Wrong(text) == "" {
					done = &log.Block{Tool: form.HandInName, Args: text}
				}
			}
		case *log.ToolStart:
			if _, ok := outs[body.For]; ok {
				started[e.Seq] = body.For
			}
		case *log.ToolEnd:
			ref, ok := started[body.Start]
			if !ok {
				continue
			}
			b := outs[ref]
			switch body.Outcome {
			case log.OutcomeOK:
				done = &b
				if b.Tool == form.HandInName {
					n++
				}
			case log.OutcomeError:
				n++
			}
		}
	}
	return n, done
}

// formEnd says that the run has to end, because it has handed in or has tried too often.
func (r *Run) formEnd() error {
	if r.form == nil {
		return nil
	}
	switch n, done := r.tries(); {
	case done != nil:
		return &endError{CauseDone}
	case n >= maxTries:
		return &endError{CauseFormNotMet}
	}
	return nil
}

// noForm tells the model that its answer has not ended the run.
func (r *Run) noForm(ctx context.Context) error {
	text := textNoWayOut
	if r.onlyForm && r.now.HoldsSchema {
		text = textNotInForm + r.form.Wrong(said(lastAnswer(r.entries).body))
	}
	_, err := r.append(ctx, &log.GoOn{Text: text})
	return err
}

// said is the text of an answer.
func said(a *log.Assistant) string {
	var out strings.Builder
	for _, b := range a.Blocks {
		if b.Type == log.BlockText {
			out.WriteString(b.Text)
		}
	}
	return out.String()
}

// askInForm lets the provider hold the schema, if the log says that the model can and no other tool is left.
func askInForm(ctx context.Context, req *door.Request, entries []log.Entry, blobs Blobs) error {
	start, ok := entries[0].Body.(*log.Start)
	if !ok || !start.OnlyForm || !Current(entries).HoldsSchema {
		return nil
	}
	text, err := blobs.GetBlob(ctx, start.Form, 0, -1)
	if err != nil {
		return err
	}
	req.Form = text
	req.Tools = slices.DeleteFunc(req.Tools, func(t door.Tool) bool { return t.Name == form.HandInName })
	req.Marks = slices.DeleteFunc(req.Marks, func(m door.Mark) bool { return m.Part == door.PartTools && m.Index >= len(req.Tools) })
	return nil
}

// handed writes into the end of a run what it has handed in.
func (r *Run) handed(ctx context.Context, end *log.End) error {
	if r.form == nil {
		return nil
	}
	var done *log.Block
	if end.Tries, done = r.tries(); done == nil || end.Cause != CauseDone {
		return nil
	}
	end.Outcome = log.OutcomeForm
	if done.Tool == form.CannotName {
		end.Outcome = log.OutcomeCannot
	}
	var err error
	end.Value, err = r.cfg.Store.PutBlob(ctx, []byte(done.Args))
	return err
}
