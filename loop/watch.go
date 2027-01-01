package loop

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

const (
	// lookEvery is how often the holder of a run reads the clock and looks for a signal.
	lookEvery = 10 * time.Second
	// longestGap is how far apart two readings may lie. Farther apart, the process stood still.
	longestGap = time.Minute
)

// errSlept says that the process stood still, as when the lid of a computer was closed.
var errSlept = errors.New("the process slept")

// errSignal says that a signal of a person waits in the inbox.
var errSignal = errors.New("a signal waits")

// Look says that a signal or an answer may have come. The run looks for one every ten seconds by itself; this makes it
// look now. It is the one method that may be called while Go runs.
func (r *Run) Look() {
	for _, c := range []chan struct{}{r.look, r.wake} {
		select {
		case c <- struct{}{}:
		default: // it is about to look anyway
		}
	}
}

// watch ends the context, and with it whatever is in flight, when the process has slept, when the running time is over
// or when a signal waits. It stops when the context ends.
func (r *Run) watch(ctx context.Context, cancel context.CancelCauseFunc) {
	go func() {
		tick := time.NewTicker(lookEvery)
		defer tick.Stop()
		for {
			told := false
			select {
			case <-ctx.Done():
				return
			case <-r.look:
				told = true
			case <-tick.C:
			}
			why := r.mustStop(ctx)
			if told && ctx.Err() != nil {
				r.Look() // the work was over in this very moment, so the next watch has to look
			}
			if why != nil {
				cancel(why)
				return
			}
		}
	}()
}

// mustStop gives the reason to cut what is in flight, or nil.
func (r *Run) mustStop(ctx context.Context) error {
	left, slept := r.clock()
	if slept {
		return errSlept
	}
	if r.Ended() == nil && left <= 0 {
		return &endError{CauseMinutes}
	}
	if waits, err := r.signalWaits(ctx); err == nil && waits {
		return errSignal
	}
	return nil
}

// readClock gives the time, and notes when the process has slept since the clock was read last. Every entry and the
// watch read it here, so no sleep is taken for running time. It compares the time of day, because the other clock of Go
// can stand still with the process. The lock must be held.
func (r *Run) readClock() time.Time {
	now := r.cfg.Now().Round(0)
	from := r.read
	r.read = now
	if len(r.entries) == 0 {
		return now
	}
	// If the clock was put back, only what lies behind the last entry counts as running time, so only that can be a sleep.
	if last := r.entries[len(r.entries)-1].At; last.After(from) {
		from = last
	}
	if gap := now.Sub(from); gap > longestGap {
		r.asleep = true
		// A run that rests does not work, so there is nothing to take off its running time.
		if !rests(r.entries) {
			r.slept += int64(gap / time.Second)
		}
	}
	return now
}

// clock gives what is left of the running time, and says whether the process has slept and nobody has dealt with that
// yet. Both come from one reading, so that a sleep is never taken for the end of the time.
func (r *Run) clock() (left time.Duration, slept bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.readClock()
	return time.Duration(r.limits.Minutes)*time.Minute - used(r.entries, now), r.asleep
}

// noteSleep writes down for how long the process slept, if it did.
func (r *Run) noteSleep(ctx context.Context) error {
	r.mu.Lock()
	seconds := r.slept
	r.slept, r.asleep = 0, false
	r.mu.Unlock()
	if seconds == 0 || r.Ended() != nil {
		return nil
	}
	_, err := r.append(ctx, &log.Resume{Program: r.cfg.Program, Open: open(r.entries), Slept: seconds})
	return err
}

// signalWaits says whether the inbox holds a signal that is not in the log.
func (r *Run) signalWaits(ctx context.Context) (bool, error) {
	items, err := r.cfg.Store.Items(ctx)
	if err != nil {
		return false, fmt.Errorf("loop: the inbox: %w", err)
	}
	for _, it := range items {
		if r.taken(it.ID) {
			continue
		}
		if body, err := log.ParseItem(it); err == nil {
			if _, ok := body.(*log.Signal); ok {
				return true, nil
			}
		}
	}
	return false, nil
}

// taken says whether an item of the inbox is in the log.
func (r *Run) taken(item string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.items[item]
}
