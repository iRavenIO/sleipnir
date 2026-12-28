package loop

import (
	"context"
	"fmt"
	"time"
)

const (
	// lookEvery is how often the holder of a run reads the clock.
	lookEvery = 10 * time.Second
	// longestGap is how far apart two readings may lie. Farther apart, the process stood still.
	longestGap = time.Minute
)

// sleptError says that the process stood still, as when the lid of a computer was closed.
type sleptError struct{ seconds int64 }

func (e *sleptError) Error() string {
	return fmt.Sprintf("the process slept for %d seconds", e.seconds)
}

// watch ends the context when the process has slept, and stops when the context ends. It compares the time of day,
// because the other clock of Go can stand still with the process.
func (r *Run) watch(ctx context.Context, cancel context.CancelCauseFunc) {
	last := r.cfg.Now().Round(0)
	go func() {
		tick := time.NewTicker(lookEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			now := r.cfg.Now().Round(0)
			if gap := now.Sub(last); gap > longestGap {
				cancel(&sleptError{int64(gap / time.Second)})
				return
			}
			last = now
		}
	}()
}
