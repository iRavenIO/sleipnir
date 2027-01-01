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
	nth   int    // the last inner call
	asked bool   // the last inner call has a question and has not begun
	runs  uint64 // the start of the last inner call while it is open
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
	case o.runs != 0:
		return errors.New("an inner call begins before the one before it is over")
	case o.asked && ref.Nth != o.nth, !o.asked && ref.Nth != o.nth+1:
		return fmt.Errorf("inner call %d follows %d", ref.Nth, o.nth)
	}
	o.nth = ref.Nth
	switch e.Body.(type) {
	case *Ask:
		if o.asked {
			return errors.New("an inner call has two questions")
		}
		o.asked = true
	case *ToolStart:
		o.asked, o.runs = false, e.Seq
	case *ToolEnd:
		o.asked = false
	}
	c.outer = &outerCalls{calls}
	return nil
}

// endInner takes the end of a call that was started. It may be an outer one, an inner one or neither.
func (c *Chain) endInner(start uint64) error {
	for i, o := range c.outer.open() {
		switch start {
		case o.seq:
			if o.runs != 0 || o.asked {
				return errors.New("an outer call ends before its inner call")
			}
			c.outer = &outerCalls{slices.Delete(slices.Clone(c.outer.list), i, i+1)}
			return nil
		case o.runs:
			calls := slices.Clone(c.outer.list)
			calls[i].runs = 0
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
