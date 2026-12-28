package loop

import (
	"context"

	"github.com/iRavenIO/sleipnir/log"
)

// The causes for which a run ends. Each belongs to one result and has one sentence for people.
const (
	CauseResumeLoop = "resume_loop"
	CauseOlderCopy  = "older_copy"
)

var ends = map[string]log.End{
	CauseResumeLoop: {Result: log.ResultFailed, Sentence: "The program stopped three times at the same step. Send a message to try it again."},
	CauseOlderCopy: {Result: log.ResultFailed, Sentence: "This is an older copy of the run. A step that may have changed something was made after it and is not in it. " +
		"Send a message to go on with this copy."},
}

// end closes the calls that are open and then ends the run. unstarted is the text for the calls that never began.
func (r *Run) end(ctx context.Context, cause, unstarted string) error {
	if err := r.closeCalls(ctx, lastAnswer(r.entries), unstarted); err != nil {
		return err
	}
	end := ends[cause]
	end.Cause = cause
	_, err := r.append(ctx, &end)
	return err
}

// Ended gives the end of the run, or nil when the run goes on. A message opens an ended run again.
func (r *Run) Ended() *log.End {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) == 0 {
		return nil
	}
	end, _ := r.entries[len(r.entries)-1].Body.(*log.End)
	return end
}
