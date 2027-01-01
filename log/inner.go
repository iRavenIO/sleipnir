package log

import (
	"errors"
	"fmt"
	"slices"
)

// outerCall is an outer call that is open, with the last of its inner calls. An inner call begins with its question or
// its start, or ends at once without either.
type outerCall struct {
	seq   uint64
	at    CallRef
	nth   int      // the last inner call
	asked bool     // the last inner call has a question and has not begun
	runs  []uint64 // the starts of the inner calls that are open. Only calls of the class read are open side by side
	reads bool     // those that are open are of the class read
}

// mayJoin says whether an entry of a new inner call may come while others are open.
func (o *outerCall) mayJoin(b Body) bool {
	switch body := b.(type) {
	case *ToolStart:
		return o.reads && body.Effect == EffectRead
	case *ToolEnd: // one that was never begun
		return o.reads
	}
	return false // whoever asks holds nothing
}

// follow checks the place of a call inside another one. The outer calls are never changed but copied, because a chain is
// copied too.
func (c *Chain) follow(e Entry) error {
	var ref CallRef
	switch body := e.Body.(type) {
	case *Ask:
		ref = body.For
	case *ToolStart:
		ref = body.For
		if body.Effect == EffectOuter {
			c.outer = &outerCalls{append(slices.Clone(c.outer.open()), outerCall{seq: e.Seq, at: body.For})}
		}
	case *ToolEnd:
		if body.For == nil {
			return c.endInner(body.Start)
		}
		ref = *body.For
	}
	if ref.In == 0 {
		return nil
	}
	calls := slices.Clone(c.outer.open())
	i := slices.IndexFunc(calls, func(o outerCall) bool { return o.seq == ref.In })
	if i < 0 {
		return fmt.Errorf("entry %d is no outer call that is open", ref.In)
	}
	o := &calls[i]
	switch {
	case o.at.Answer != ref.Answer || o.at.Block != ref.Block:
		return errors.New("an inner call names another place than its outer call")
	case len(o.runs) > 0 && !o.mayJoin(e.Body):
		return errors.New("an inner call begins before the one before it is over")
	case o.asked && ref.Nth != o.nth, !o.asked && ref.Nth != o.nth+1:
		return fmt.Errorf("inner call %d follows %d", ref.Nth, o.nth)
	}
	o.nth = ref.Nth
	switch body := e.Body.(type) {
	case *Ask:
		o.asked = true
	case *ToolStart:
		o.asked, o.runs, o.reads = false, append(slices.Clone(o.runs), e.Seq), body.Effect == EffectRead
	case *ToolEnd:
		o.asked = false
	}
	c.outer = &outerCalls{calls}
	return nil
}

// endInner takes the end of a call that was started. It may be an outer one, an inner one or neither.
func (c *Chain) endInner(start uint64) error {
	for i, o := range c.outer.open() {
		at := slices.Index(o.runs, start)
		switch {
		case start == o.seq:
			if len(o.runs) > 0 || o.asked {
				return errors.New("an outer call ends before its inner call")
			}
			c.outer = &outerCalls{slices.Delete(slices.Clone(c.outer.list), i, i+1)}
			return nil
		case at >= 0:
			calls := slices.Clone(c.outer.list)
			calls[i].runs = slices.Delete(slices.Clone(o.runs), at, at+1)
			c.outer = &outerCalls{calls}
			return nil
		}
	}
	return nil
}

type outerCalls struct{ list []outerCall }

func (o *outerCalls) open() []outerCall {
	if o == nil {
		return nil
	}
	return o.list
}
