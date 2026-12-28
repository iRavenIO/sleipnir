package loop

import (
	"context"
	"fmt"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

// A log can be put back to an older copy of itself, from a backup or by a program that synchronises folders. The copy is
// whole and its chain is right, but a call that the real run made may be missing in it. This file finds such a copy.

type olderState int

const (
	notOlder olderState = iota
	older
	// refusalBegun: the log says that it is an older copy, and the program stopped before the run was ended.
	refusalBegun
)

// isOlder compares the log with the number that the keeper has. A number that a person has accepted with an older copy
// says nothing new any more.
func isOlder(entries []log.Entry, kept uint64, known bool, restoredBefore time.Time) olderState {
	last := entries[len(entries)-1]
	seen, accepted, begun := last.Seq, time.Time{}, false
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.Resume:
			if c := body.OlderCopy; c != nil {
				begun = !c.Accepted
				if c.Accepted {
					seen, accepted = max(seen, c.Keeper), e.At
				}
			}
		case *log.End:
			begun = false
		}
	}
	switch {
	case begun:
		return refusalBegun
	case !known, kept > seen, last.At.Before(restoredBefore) && accepted.Before(restoredBefore):
		return older
	}
	return notOlder
}

// refuse ends a run that is an older copy. No call runs, also none that has no start in this log: just those may have
// run after the copy was made.
func (r *Run) refuse(ctx context.Context, kept uint64, begun bool) error {
	if !begun {
		copied := &log.OlderCopy{Log: uint64(len(r.entries)), Keeper: kept}
		if _, err := r.append(ctx, &log.Resume{Program: r.cfg.Program, Open: open(r.entries), OlderCopy: copied}); err != nil {
			return err
		}
	}
	if err := r.closeCalls(ctx, lastAnswer(r.entries), textOlder); err != nil {
		return err
	}
	// What waits was sent to the run as it was. Only a message that comes after the end is a yes to the older copy. One
	// that comes in the moment between this and the end counts as a yes too: nothing here can tell the two apart.
	items, err := r.cfg.Store.Items(ctx)
	if err != nil {
		return fmt.Errorf("loop: the inbox: %w", err)
	}
	for _, it := range items {
		if err := r.cfg.Store.DoneItem(ctx, it.ID); err != nil {
			return fmt.Errorf("loop: the inbox: %w", err)
		}
	}
	return r.end(ctx, CauseOlderCopy, textOlder)
}

// refused says whether the run has ended as an older copy and nobody has accepted that.
func (r *Run) refused() bool {
	end := r.Ended()
	return end != nil && end.Cause == CauseOlderCopy
}

// accept writes, in front of the first message to a refused run, that the person goes on with the older copy. The keeper
// hears of that entry before it is written. After it, a crash in between would leave a run that a keeper may not know,
// and the message that is the yes would be thrown away with the next refusal.
func (r *Run) accept(ctx context.Context) error {
	if !r.refused() {
		return nil
	}
	kept, _, err := r.cfg.Keeper.Last(ctx, r.id)
	if err != nil {
		return fmt.Errorf("loop: the keeper: %w", err)
	}
	last := uint64(len(r.entries))
	if err := r.cfg.Keeper.Note(ctx, r.id, last+1); err != nil {
		return fmt.Errorf("loop: the keeper: %w", err)
	}
	_, err = r.append(ctx, &log.Resume{Program: r.cfg.Program, Open: []uint64{}, OlderCopy: &log.OlderCopy{Log: last, Keeper: kept, Accepted: true}})
	return err
}
