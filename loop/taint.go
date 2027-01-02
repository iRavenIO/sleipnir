package loop

import (
	"context"
	"encoding/json/jsontext"
	"net/url"
	"strings"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
)

// No check makes a model deaf to a text that it reads. So once a text from outside has entered a run, nothing leaves the
// run without a question, also no call that only reads: an address can carry a secret out.

// Reacher is a tool that reads pages of the internet, such as fetch. The policy decides by the address of a call, and a
// yes for the whole run holds for its host only.
type Reacher interface {
	Address(args jsontext.Value) (*url.URL, error)
}

const (
	textMarked  = "Text from outside has entered this run, and from then on a rule does not allow this call. It was not run."
	touchMarked = "Text from outside has entered this run, so this call may not be what you want. "
)

// verdict is what the policy makes of one call.
type verdict struct {
	policy.Decision
	why    string // for the model, if the call is denied
	target string // what a yes for the whole run holds for
	marked bool   // the decision is one after the mark
}

// isOutward says whether a tool reaches out of the run.
func (r *Run) isOutward(name string) bool {
	_, reaches := r.tools[name].Tool.(Reacher)
	if t, ok := r.tools[name].Tool.(tool.Outward); ok && t.IsOutward() {
		return true
	}
	return reaches || name == "fetch" || strings.HasPrefix(name, "mcp__")
}

// judgeCall says what the policy makes of a call.
func (r *Run) judgeCall(name, args string) verdict { return r.judgeAs(name, args, r.person) }

// judgeAs says what the policy would make of it with a person there, or without one.
func (r *Run) judgeAs(name, args string, person bool) verdict {
	v := verdict{Decision: r.cfg.Policy.Tool(name, person), why: textForbidden, target: name}
	if name == tool.ScriptName && !r.cfg.Policy.Script {
		v.Decision = policy.Deny
		return v
	}
	rule, named := r.cfg.Policy.Rule(name)
	if r.isOwn(name) && !named {
		v.Decision = policy.Allow
	}
	if reacher, ok := r.tools[name].Tool.(Reacher); ok {
		u, err := reacher.Address(jsontext.Value(args))
		if err != nil {
			return verdict{Decision: policy.Deny, why: err.Error() + " The call was not run."}
		}
		v.target = name + " " + strings.ToLower(u.Host)
		// That a rule allows the tool is not enough. The address needs a rule too.
		if !named || rule == policy.Allow {
			switch {
			case r.cfg.Policy.MayFetch(u):
				v.Decision = policy.Allow
			case person:
				v.Decision = policy.Ask
			default:
				v.Decision = policy.Deny
			}
		}
	}
	if v.Decision == policy.Deny || !r.isOutward(name) || markedAt(r.Entries()) == 0 {
		return v
	}
	v.marked = true
	switch r.cfg.Policy.AfterMark(person) {
	case policy.Deny:
		v.Decision, v.why = policy.Deny, textMarked
	case policy.Ask:
		v.Decision = policy.Ask
	}
	return v
}

// markedAt gives the number of the first mark, or 0.
func markedAt(entries []log.Entry) uint64 {
	for _, e := range entries {
		if e.Body.Kind() == log.KindMark {
			return e.Seq
		}
	}
	return 0
}

// mark writes that text from outside has entered the run, unless that stands in the log already. entry is the one that
// brought it, or 0.
func (r *Run) mark(ctx context.Context, entry uint64, cause string) error {
	r.marking.Lock() // calls that read run side by side
	defer r.marking.Unlock()
	if markedAt(r.Entries()) != 0 {
		return nil
	}
	_, err := r.append(ctx, &log.Mark{Entry: entry, Cause: cause})
	return err
}

// causeStranger is the cause of a mark that a run has because everything in its folder comes from a stranger.
const causeStranger = "agent.paths.stranger"

// causeTakenUp is the cause of a mark that a run has because nobody knows who could write into its log.
const causeTakenUp = "taken_up"

// causeTask is the cause of a mark that a run has because its task comes from a stranger.
const causeTask = "task"

// markOutside writes the mark once a result from outside stands in the log. It runs before the model can read that
// result, so each call that the model makes with it in mind is one after the mark, also if a crash came in between.
func (r *Run) markOutside(ctx context.Context) error {
	if markedAt(r.entries) != 0 {
		return nil
	}
	if r.cfg.Policy.Paths.AllStranger() {
		return r.mark(ctx, 0, causeStranger)
	}
	if r.doubts {
		return r.mark(ctx, 0, causeTakenUp)
	}
	if start, ok := r.entries[0].Body.(*log.Start); ok && start.Marked {
		return r.mark(ctx, 0, causeOf(start))
	}
	tools := map[uint64]string{}
	for _, e := range r.entries {
		switch body := e.Body.(type) {
		case *log.ToolStart:
			tools[e.Seq] = body.Tool
		case *log.ToolEnd:
			// The text of an error can come from outside too. The other outcomes have texts of this program.
			name := tools[body.Start]
			if name != "" && r.isOutward(name) && (body.Outcome == log.OutcomeOK || body.Outcome == log.OutcomeError) {
				return r.mark(ctx, e.Seq, name)
			}
		}
	}
	return nil
}
