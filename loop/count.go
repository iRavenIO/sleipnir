package loop

import (
	"fmt"
	"slices"
	"time"

	"github.com/iRavenIO/sleipnir/door"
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

// lower gives the lower one of each limit, that of the policy or that of the run.
func (r *Run) lower(l log.Limits) log.Limits {
	l.Turns, l.Minutes, l.ModelCalls = r.cfg.Policy.Limits.Lower(l.Turns, l.Minutes, l.ModelCalls)
	return l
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
		case *log.Compact:
			if body.Reset {
				return n
			}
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
			if body.For.In != 0 {
				continue // a script may have a reason, and it has a limit of its own
			}
			if newest == nil {
				newest = body
			}
			if body.Tool != newest.Tool || body.ArgsSHA256 != newest.ArgsSHA256 {
				return n
			}
			n++
		case *log.Compact:
			if body.Reset {
				return n
			}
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
	if root := r.tree.root; root != r { // the time is that of the whole tree
		if left, _ := root.clock(); left <= 0 {
			return &endError{CauseMinutes}
		}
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
	case !r.cfg.Policy.MayUse(r.now.Model):
		return &endError{CausePolicy}
	case r.tree.full():
		return &endError{CauseModelCalls}
	case turns(r.entries) >= r.limits.Turns:
		return &endError{CauseTurns}
	}
	return r.mayCall()
}

const (
	// bytesPerToken says how a text is counted that no provider has counted yet. In a script whose letters have several
	// bytes a letter is often a token, so bytes come nearer than letters.
	bytesPerToken = 3
	// minReserve is the least that stays free in the window, in tokens.
	minReserve = 16_000
	// MinWindow is the smallest window that leaves room for the work beside the reserve.
	MinWindow = 2 * minReserve
)

// reserve is what stays free of a window.
func reserve(window int) int { return max(window*15/100, minReserve) }

// part is a size in tokens. In a small window it is that fraction of the room.
func part(size, window, fraction int) int {
	if window == 0 {
		return size
	}
	return min(size, (window-reserve(window))/fraction)
}

// room is how many tokens a request may have. The answer must fit behind it, but it never takes more than half.
func (r *Run) room() int {
	return r.now.Window - max(reserve(r.now.Window), min(r.cfg.MaxTokens, r.now.Window/2))
}

// tokens says how large a request is. The provider has counted all up to the last answer, and only what came since is an
// estimate. After a compaction or a change of the model, or without a count, all of it is one.
func tokens(req *door.Request, entries []log.Entry) int {
	for _, e := range slices.Backward(entries) {
		if e.Body.Kind() == log.KindCompact || isChange(e) {
			break
		}
		a, ok := e.Body.(*log.Assistant)
		if !ok {
			continue
		}
		counted := a.Usage.Input + a.Usage.CacheRead + a.Usage.CacheWrite + a.Usage.Output
		size, found := 0, false
	behind:
		for _, m := range slices.Backward(req.Messages) {
			for _, b := range slices.Backward(m.Blocks) {
				if b.Answer == e.Seq {
					found = true
					break behind
				}
				size += blockSize(b)
			}
		}
		if counted == 0 || !found {
			break
		}
		return counted + size/bytesPerToken
	}
	size := len(req.System1)
	for _, t := range req.Tools {
		size += len(t.Name) + len(t.Description) + len(t.Schema)
	}
	for _, s := range req.System2 {
		size += len(s)
	}
	for _, m := range req.Messages {
		for _, b := range m.Blocks {
			size += blockSize(b)
		}
	}
	return size / bytesPerToken
}

func blockSize(b door.Block) int {
	return max(len(b.Text)+len(b.Tool)+len(b.Args), len(b.Opaque))
}
