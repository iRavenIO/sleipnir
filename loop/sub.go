package loop

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
)

// A subagent is a run with a log of its own that a call of the tool agent has started. Its id comes from that call, so
// the same call after a crash finds the same run and goes on with it. It lives in the process that holds its root.

const (
	textSubagent = "You are a subagent. Another run has given you a part of its work, and nobody else reads what you write. " +
		"Do the task with the tools that you have. Your last answer is all that the other run gets, so it has to hold the whole result, and also what you could not do."
	textAskParent = "This call needs the yes of a person, and a subagent asks nobody. It was not run. " +
		"The run that gave you the task can make it: say so in your last answer."
	textDeep       = "A subagent here cannot have a subagent of its own."
	textNoTask     = "The arguments are task, a text, and tools, a list of names."
	textOtherAgent = "No subagent was started, because the log of another one stands in its place. Call the tool again."
	textSubStopped = "The subagent was stopped before its work was done. What it did until then stays done."
	textSubEnded   = "The subagent ended before its work was done. %s What it did until then stays done."
)

// causeParent is the cause of a mark that a subagent has because its parent had one.
const causeParent = "parent"

// tree is what a run and all runs below it share.
type tree struct {
	root  *Run
	slots chan struct{} // one for each subagent at work

	mu    sync.Mutex
	calls int // how many model calls have begun in the whole tree
}

func (t *tree) full() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls >= t.root.limits.ModelCalls
}

// take counts one more model call, if the root may still make one.
func (t *tree) take() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.calls >= t.root.limits.ModelCalls {
		return false
	}
	t.calls++
	return true
}

// beginAsk writes that a model call begins.
func (r *Run) beginAsk(ctx context.Context) error {
	if !r.tree.take() {
		return &endError{CauseModelCalls}
	}
	_, err := r.append(ctx, &log.ModelStart{Call: r.calls + 1})
	return err
}

func isAgent(t tool.Tool) bool {
	_, ok := t.(tool.Agent)
	return ok
}

// isBeside says whether a call may run beside others.
func (t knownTool) isBeside() bool { return t.effect == log.EffectRead || isAgent(t.Tool) }

// slot waits until the tree may have one more subagent at work. A subagent that waits for its own does not work, so one
// of those can have its slot.
func (r *Run) slot(ctx context.Context) (free func(), err error) {
	select {
	case r.tree.slots <- struct{}{}:
		return func() { <-r.tree.slots }, nil
	case r.lent <- struct{}{}:
		return func() { <-r.lent }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// runAgent goes on with the subagent of a call until it has ended, and closes the call. If the run stops for another
// reason than a person or its own end, the call stays open, and whoever takes the run up goes on with the subagent.
func (r *Run) runAgent(ctx context.Context, seq uint64, args string) {
	outcome, result, open := r.agent(ctx, seq, args)
	if !open {
		_ = r.over(ctx, seq, tool.AgentName, args, outcome, result)
	}
}

func (r *Run) agent(ctx context.Context, seq uint64, args string) (outcome log.Outcome, result tool.Result, open bool) {
	var a struct {
		Task  string    `json:"task"`
		Tools *[]string `json:"tools"`
	}
	failed := func(text string) (log.Outcome, tool.Result, bool) {
		return log.OutcomeError, tool.Result{Text: text}, false
	}
	if json.Unmarshal([]byte(args), &a) != nil || strings.TrimSpace(a.Task) == "" {
		return failed(textNoTask)
	}
	if r.depth >= r.cfg.Policy.Subagents.Deepest() {
		return failed(textDeep)
	}
	cfg := r.cfg
	if a.Tools != nil {
		var none string
		if cfg.Tools, none = r.chosen(*a.Tools); none != "" {
			return failed(fmt.Sprintf(textNoTool, none))
		}
		if !slices.Contains(*a.Tools, tool.AgentName) {
			cfg.Subs = nil
		}
	}
	lost := func(err error) (log.Outcome, tool.Result, bool) {
		r.cfg.Report(fmt.Sprintf("the subagent of call %s/%d was lost: %s", r.id, seq, err))
		return log.OutcomeUnknown, tool.Result{Text: textUnknown}, false
	}

	var child *Run
	free, err := r.slot(ctx)
	if err == nil {
		defer free()
		id := log.ChildRunID(r.id, seq)
		store, openErr := r.cfg.Subs(ctx, id)
		if openErr != nil {
			if ctx.Err() == nil {
				return lost(openErr)
			}
		} else {
			defer closeStore(store)
			cfg.Store, cfg.Door, cfg.parent = store, r.door, r
			cfg.Asker, cfg.Emit, cfg.LeaveAtAsk, cfg.Points.BeforeEnd = nil, nil, false, nil
			cfg.Report = func(text string) { r.cfg.Report("subagent " + id + ": " + text) }
			if r.depth+1 >= r.cfg.Policy.Subagents.Deepest() {
				cfg.Subs = nil
			}
			child, err = r.takeUpChild(ctx, cfg, log.Parent{Run: r.id, Seq: seq, Depth: r.depth + 1}, id, a.Task)
			if err == nil && child != nil {
				_, err = child.Go(ctx)
			}
		}
	}
	if errors.Is(err, errOtherAgent) {
		return failed(textOtherAgent)
	}
	if ctx.Err() != nil && (child == nil || child.Ended() == nil) {
		return r.stopAgent(ctx, child)
	}
	if err != nil {
		if child != nil {
			result.Outside = markedAt(child.Entries()) != 0
		}
		outcome, text, open := lost(err)
		text.Outside = result.Outside
		return outcome, text, open
	}
	return resultOf(child)
}

// stopAgent decides what becomes of a subagent when the run above it is cut off.
func (r *Run) stopAgent(ctx context.Context, child *Run) (log.Outcome, tool.Result, bool) {
	cause := ""
	why := context.Cause(ctx)
	if must := (*endError)(nil); errors.As(why, &must) {
		cause = must.cause
	} else if errors.Is(why, errSignal) {
		cause = CausePerson
	}
	if cause == "" {
		return "", tool.Result{}, true
	}
	if child == nil {
		return log.OutcomeInterrupted, tool.Result{Text: textStopped}, false
	}
	if child.failure() == nil {
		if err := child.end(context.WithoutCancel(ctx), cause, textEnded); err != nil {
			child.cfg.Report("its end was not written: " + err.Error())
		}
	}
	return log.OutcomeInterrupted, tool.Result{Text: textSubStopped, Outside: markedAt(child.Entries()) != 0}, false
}

// resultOf gives what the run above reads of a subagent that has ended.
func resultOf(child *Run) (log.Outcome, tool.Result, bool) {
	end, answer := child.Ended(), ""
	if last := lastAnswer(child.entries); last.body != nil {
		for _, b := range last.body.Blocks {
			if b.Type == log.BlockText {
				answer += b.Text
			}
		}
	}
	result := tool.Result{Text: answer, Outside: markedAt(child.entries) != 0}
	switch end.Cause {
	case CauseDone:
		return log.OutcomeOK, result, false
	case CauseOlderCopy:
		result.Text = end.Sentence
		return log.OutcomeUnknown, result, false
	}
	result.Text = fmt.Sprintf(textSubEnded, end.Sentence)
	if answer != "" {
		result.Text += " Its last answer:\n" + answer
	}
	return log.OutcomeError, result, false
}

var errOtherAgent = errors.New("loop: the log belongs to another subagent")

// takeUpChild begins a subagent, or takes it up from its log.
func (r *Run) takeUpChild(ctx context.Context, cfg Config, parent log.Parent, id, task string) (*Run, error) {
	opt := ResumeOptions{RestoredBefore: r.restored}
	if r.doubts {
		opt.Anew = &Anew{Limits: r.limits}
	}
	child, err := Resume(ctx, cfg, opt)
	switch {
	case errors.Is(err, ErrNoRun):
		start := r.Entries()[0].Body.(*log.Start)
		c := Create{
			Run: id, Model: r.now.Model, Door: r.now.Door, Window: r.now.Window, Task: task, Limits: r.limits,
			Processes: start.Processes, Policies: start.Policies, Parent: &parent,
		}
		for _, sum := range start.System2 {
			text, err := r.cfg.Store.GetBlob(ctx, sum, 0, -1)
			if err != nil {
				return nil, err
			}
			c.System = append(c.System, string(text))
		}
		c.System = append(c.System, textSubagent)
		if child, err = Start(ctx, cfg, c); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		// A log that was put back can come to the same number with another call.
		entries := child.Entries()
		start := entries[0].Body.(*log.Start)
		if start.Parent == nil || *start.Parent != parent {
			return nil, errOtherAgent
		}
		for _, e := range entries {
			if first, ok := e.Body.(*log.User); ok {
				if first.Text != task {
					return nil, errOtherAgent
				}
				break
			}
		}
	}
	if child.Ended() == nil && markedAt(r.Entries()) != 0 {
		return child, child.mark(ctx, 0, causeParent)
	}
	return child, nil
}

// chosen gives the tools with these names, or the first name that this run has no tool for. With a tool that the model
// has to look for come the two that lead to it.
func (r *Run) chosen(names []string) (tools []tool.Tool, none string) {
	hidden := false
	for _, n := range names {
		t, known := r.tools[n]
		if !known {
			return nil, n
		}
		h, ok := t.Tool.(tool.Hidden)
		hidden = hidden || ok && h.IsHidden()
	}
	for _, t := range r.cfg.Tools {
		name := t.Name()
		if slices.Contains(names, name) || hidden && (name == tool.SearchName || name == tool.CallName) {
			tools = append(tools, t)
		}
	}
	return tools, ""
}

// agentCalls gives the numbers of the calls that started a subagent.
func agentCalls(entries []log.Entry) (out []uint64) {
	for _, e := range entries {
		if s, ok := e.Body.(*log.ToolStart); ok && s.Tool == tool.AgentName && s.Effect == log.EffectRepeat {
			out = append(out, e.Seq)
		}
	}
	return out
}

// below counts the model calls of all runs below one, and says when the last of them has come forward.
func (r *Run) below(ctx context.Context, id string, entries []log.Entry) (calls int, moved time.Time) {
	if r.cfg.Subs == nil {
		return 0, moved
	}
	for _, seq := range agentCalls(entries) {
		id := log.ChildRunID(id, seq)
		store, err := r.cfg.Subs(ctx, id)
		var sub []log.Entry
		if err == nil {
			sub, err = store.Read(ctx, 1)
			closeStore(store)
		}
		if err != nil {
			r.cfg.Report(fmt.Sprintf("the log of the subagent %s cannot be read: %s", id, err))
			continue
		}
		for _, e := range sub {
			switch e.Body.(type) {
			case *log.ModelStart:
				calls++
			case *log.Assistant, *log.ToolEnd:
				if e.At.After(moved) {
					moved = e.At
				}
			}
		}
		more, later := r.below(ctx, id, sub)
		calls += more
		if later.After(moved) {
			moved = later
		}
	}
	return calls, moved
}

// endAgents ends the subagents whose calls are closed without going on, because a person has stopped the run while no
// program held it.
func (r *Run) endAgents(ctx context.Context, last lastCalls) error {
	if r.cfg.Subs == nil {
		return nil
	}
	for ref, start := range last.started {
		if last.closed[ref] || !isAgent(r.tools[start.body.Tool].Tool) {
			continue
		}
		store, err := r.cfg.Subs(ctx, log.ChildRunID(r.id, start.seq))
		if err != nil {
			return err
		}
		cfg := r.cfg
		cfg.Store, cfg.parent = store, r
		child, err := Resume(ctx, cfg, ResumeOptions{})
		if err == nil && child.Ended() == nil {
			if err = child.endAgents(ctx, lastAnswer(child.entries)); err == nil {
				err = child.end(ctx, CausePerson, textEnded)
			}
		}
		closeStore(store)
		if err != nil && !errors.Is(err, ErrNoRun) {
			return fmt.Errorf("loop: the end of a subagent: %w", err)
		}
	}
	return nil
}

func closeStore(s log.Store) {
	if c, ok := s.(io.Closer); ok {
		_ = c.Close()
	}
}

// needsParent says whether only a yes is missing for a call that a subagent may not make.
func (r *Run) needsParent(name, args string) bool {
	return r.cfg.parent != nil && r.judgeAs(name, args, true).Decision == policy.Ask
}
