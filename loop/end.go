package loop

import (
	"context"

	"github.com/iRavenIO/sleipnir/log"
)

// The causes for which a run ends. Each belongs to one result and has one sentence for people.
const (
	CauseDone             = "done"
	CauseTurns            = "turns"
	CauseMinutes          = "minutes"
	CauseModelCalls       = "model_calls"
	CauseLoop             = "loop"
	CauseCeiling          = "ceiling"
	CauseCeilingShared    = "ceiling_shared"
	CauseNoCeiling        = "no_ceiling"
	CausePerson           = "person"
	CausePlace            = "place"
	CauseModelUnavailable = "model_unavailable"
	CauseModelRefused     = "model_refused"
	CauseContextFull      = "context_full"
	CauseCutOff           = "cut_off"
	CauseResumeLoop       = "resume_loop"
	CauseOlderCopy        = "older_copy"
	CausePolicy           = "policy"
	CauseGuard            = "guard"
	CauseFormNotMet       = "form_not_met"
)

var ends = map[string]log.End{
	CauseDone:             {Result: log.ResultCompleted, Sentence: "The model has finished."},
	CauseTurns:            {Result: log.ResultStopped, Sentence: "The run has used all turns that it has for one message. Send a message to go on."},
	CauseMinutes:          {Result: log.ResultStopped, Sentence: "The run has used all of its running time."},
	CauseModelCalls:       {Result: log.ResultStopped, Sentence: "The run has used all of its model calls."},
	CauseLoop:             {Result: log.ResultStopped, Sentence: "The model made the same call five times in a row. Send a message to go on."},
	CauseCeiling:          {Result: log.ResultStopped, Sentence: "The spending limit of the run was reached."},
	CauseCeilingShared:    {Result: log.ResultStopped, Sentence: "A spending limit that the run shares with others was reached. Send a message to go on."},
	CauseNoCeiling:        {Result: log.ResultFailed, Sentence: "Nothing holds the run to its spending limit, so no model is asked for it."},
	CausePerson:           {Result: log.ResultStopped, Sentence: "A person stopped the run."},
	CausePlace:            {Result: log.ResultStopped, Sentence: "The place where the run lives stopped it."},
	CauseModelUnavailable: {Result: log.ResultFailed, Sentence: "The model could not be reached. Send a message to try again."},
	CauseModelRefused:     {Result: log.ResultFailed, Sentence: "The model refused to answer."},
	CauseContextFull:      {Result: log.ResultFailed, Sentence: "The run no longer fits into the window of the model."},
	CauseCutOff:           {Result: log.ResultFailed, Sentence: "The answer of the model was cut off four times in a row. Send a message to go on."},
	CauseResumeLoop:       {Result: log.ResultFailed, Sentence: "The program stopped three times at the same step. Send a message to try it again."},
	CauseOlderCopy: {Result: log.ResultFailed, Sentence: "This is an older copy of the run. A step that may have changed something was made after it and is not in it. " +
		"Send a message to go on with this copy."},
	CausePolicy:     {Result: log.ResultFailed, Sentence: "The policy forbids something that this run needs."},
	CauseFormNotMet: {Result: log.ResultFailed, Sentence: "What the model handed in did not fit the form three times."},
	CauseGuard:      {Result: log.ResultFailed, Sentence: "A guard refused what was sent to the model."},
}

const textEnded = "This call was not run, because the run ended first."

// endError says that the run has to end, and for which cause.
type endError struct{ cause string }

func (e *endError) Error() string { return "the run ends: " + e.cause }

// end closes the calls that are open and then ends the run. unstarted is the text for the calls that never began.
func (r *Run) end(ctx context.Context, cause, unstarted string) error {
	if err := r.closeCalls(ctx, lastAnswer(r.entries), unstarted); err != nil {
		return err
	}
	if err := r.noteSleep(ctx); err != nil {
		return err
	}
	end := ends[cause]
	end.Cause = cause
	if err := r.handed(ctx, &end); err != nil {
		return err
	}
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
