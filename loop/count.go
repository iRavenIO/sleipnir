package loop

import (
	"fmt"
	"slices"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

// The limits of a run whose creator names none. A creator can only go below them.
const (
	maxTurns      = 50
	maxMinutes    = 30
	maxModelCalls = 300
)

const (
	// maxSame is how often in a row the model may make the same call.
	maxSame = 5
	// maxCut is how often in a row an answer that was cut off is asked to go on.
	maxCut = 3
)

func fillLimits(l log.Limits) (log.Limits, error) {
	for _, m := range []struct {
		name  string
		value *int
		most  int
	}{{"turns", &l.Turns, maxTurns}, {"minutes", &l.Minutes, maxMinutes}, {"model calls", &l.ModelCalls, maxModelCalls}} {
		if *m.value == 0 {
			*m.value = m.most
		}
		if *m.value < 0 || *m.value > m.most {
			return l, fmt.Errorf("loop: a run can have 1 to %d %s, not %d", m.most, m.name, *m.value)
		}
	}
	return l, nil
}

// All that is counted here is read from the log, so a run that is taken up goes on with the same numbers.

// rests says whether a run with these entries does not work now: it has ended, or it waits for a person.
func rests(entries []log.Entry) bool {
	var o openEntries
	for _, e := range entries {
		o.see(e)
	}
	_, ended := entries[len(entries)-1].Body.(*log.End)
	return ended || len(o.asks) > 0
}

// used is how long the run has worked until now. It has not worked while it rested, nor between a crash and the moment
// it was taken up.
func used(entries []log.Entry, now time.Time) time.Duration {
	// recent is the part of the sum since the last resume. A sleep lies in there, and takes off no more than that.
	var sum, recent time.Duration
	var o openEntries
	rested := true
	for i, e := range entries {
		if i > 0 && !rested {
			recent += max(0, e.At.Sub(entries[i-1].At))
		}
		if resume, ok := e.Body.(*log.Resume); ok {
			if resume.Slept == 0 && !rested {
				recent -= max(0, e.At.Sub(entries[i-1].At))
			}
			sum += max(0, recent-time.Duration(resume.Slept)*time.Second)
			recent = 0
		}
		o.see(e)
		_, ended := e.Body.(*log.End)
		rested = ended || len(o.asks) > 0
	}
	if !rested {
		recent += max(0, now.Sub(entries[len(entries)-1].At))
	}
	return sum + recent
}

// turns counts the answers since the newest message.
func turns(entries []log.Entry) int {
	n := 0
	for _, e := range slices.Backward(entries) {
		switch e.Body.(type) {
		case *log.Assistant:
			n++
		case *log.User:
			return n
		}
	}
	return n
}

// cuts counts the answers in a row, up to the newest one, that did not come to their end.
func cuts(entries []log.Entry) int {
	n := 0
	for _, e := range slices.Backward(entries) {
		switch body := e.Body.(type) {
		case *log.Assistant:
			if !wasCut(body.Stop) {
				return n
			}
			n++
		case *log.User:
			return n
		}
	}
	return n
}

func wasCut(stop log.Stop) bool { return stop == log.StopLength || stop == log.StopInvalid }

// same counts how often in a row the newest call was started since the newest message.
func same(entries []log.Entry) int {
	n := 0
	var newest *log.ToolStart
	for _, e := range slices.Backward(entries) {
		switch body := e.Body.(type) {
		case *log.ToolStart:
			if newest == nil {
				newest = body
			}
			if body.Tool != newest.Tool || body.ArgsSHA256 != newest.ArgsSHA256 {
				return n
			}
			n++
		case *log.User:
			return n
		}
	}
	return n
}

// mayCall says whether a tool may be run now.
func (r *Run) mayCall() error {
	left, slept := r.clock()
	if slept {
		return errSlept
	}
	if same(r.Entries()) >= maxSame {
		return &endError{CauseLoop}
	}
	if left <= 0 {
		return &endError{CauseMinutes}
	}
	return nil
}

// mayAsk says whether the model may be asked now.
func (r *Run) mayAsk() error {
	switch {
	case r.calls >= r.limits.ModelCalls:
		return &endError{CauseModelCalls}
	case turns(r.entries) >= r.limits.Turns:
		return &endError{CauseTurns}
	}
	return r.mayCall()
}
