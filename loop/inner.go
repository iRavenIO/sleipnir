package loop

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/form"
)

// An outer call is one that makes other calls, such as a script that a model wrote. Each inner call has the promise of
// any other: it stands in the log before it runs, and it never runs twice without anybody knowing. The outer call itself
// does nothing but that, so after a crash it runs again from its beginning, and the inner calls that are over give what
// the log holds.

const (
	textTooManyInner = "This call makes too many calls of its own. This one was not run."
	textOnlyOuter    = "The tool %s cannot be called from inside another call."
	textLongArgs     = "The arguments of this call are longer than 1 MiB. It was not run."
	textNoTool       = "There is no tool with the name %.80q."
)

// maxInnerArgs bounds the arguments of an inner call. They stand in the log, and a line that is too long would stop the run
// again and again.
const maxInnerArgs = 1 << 20

// onlyOuter names kinds of tools that no other call can make, beside those of the class outer.
var onlyOuter = []string{tool.ScriptName, tool.AgentName, form.HandInName, form.CannotName}

var (
	errOtherCall = errors.New("run again, it made another inner call than before")
	errOver      = errors.New("loop: the outer call is over")
)

// isOfThisModule says whether a tool was written here. Only such a tool can have the class outer: the class says that
// running it twice does no harm, and about a foreign tool nobody here can know that.
func isOfThisModule(t tool.Tool) bool {
	kind := reflect.TypeOf(t)
	for kind.Kind() == reflect.Pointer {
		kind = kind.Elem()
	}
	return strings.HasPrefix(kind.PkgPath()+"/", "github.com/iRavenIO/sleipnir/") && !strings.HasPrefix(t.Name(), "mcp__")
}

// outerRun is an outer call at work.
type outerRun struct {
	r   *Run
	at  log.CallRef
	seq uint64

	mu   sync.Mutex // an outer call makes one inner call, or one group of them, at a time
	nth  int
	over bool
	stop error // why the run cannot go on
}

// runOuter runs an outer call. An error says that the run has to stop, and then the call stays open.
func (r *Run) runOuter(ctx context.Context, t knownTool, seq uint64, start *log.ToolStart, args string) error {
	o := &outerRun{r: r, at: start.For, seq: seq}
	how, result := runTool(ctx, t, tool.Call{
		Name: fmt.Sprintf("%s/%d", r.id, seq), Args: jsontext.Value(args), Paths: r.cfg.Policy.Paths, Inner: o.call, Together: o.together,
	})
	o.mu.Lock()
	o.over = true
	stop := o.stop
	o.mu.Unlock()
	switch {
	case errors.Is(stop, errOtherCall):
		// What the log holds belongs to other calls. To go on would mix two runs of it, and to stop would stop each time.
		if err := r.closeOuter(ctx, seq, textStopped); err != nil {
			return err
		}
		how, result = wasLost, tool.Result{Text: stop.Error()}
	case stop != nil:
		return stop
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	end := &log.ToolEnd{Start: seq, Outcome: log.OutcomeOK}
	switch how {
	case hasFailed:
		end.Outcome = log.OutcomeError
	case wasLost:
		r.cfg.Report(fmt.Sprintf("call %s/%d of the tool %s was lost: %s", r.id, seq, t.Name(), result.Text))
		end.Outcome, result = log.OutcomeUnknown, tool.Result{Text: textUnknown}
	}
	if result.Outside {
		if err := r.mark(ctx, seq, t.Name()); err != nil {
			return err
		}
	}
	if err := r.afterTool(ctx, end, fmt.Sprintf("%s/%d", r.id, seq), t.Name(), args, result.Text); err != nil {
		return err
	}
	_, err := r.append(ctx, end)
	return err
}

// call makes the next inner call, or gives what the log holds of it.
func (o *outerRun) call(ctx context.Context, name string, args jsontext.Value) (tool.Inner, error) {
	got, err := o.together(ctx, []tool.InnerCall{{Tool: name, Args: args}})
	if err != nil {
		return tool.Inner{}, err
	}
	return got[0], nil
}

// together makes the next inner calls. Those of the class read run side by side.
func (o *outerRun) together(ctx context.Context, calls []tool.InnerCall) ([]tool.Inner, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.over {
		return nil, errOver
	}
	if o.stop != nil {
		return nil, o.stop
	}
	got, err := o.run(ctx, calls)
	if err == nil {
		// The outer call reads the results now and can put them into its next call, so the mark cannot wait for its end.
		err = o.r.markOutside(ctx)
	}
	if err != nil {
		o.stop = err
		return nil, err
	}
	return got, nil
}

func (o *outerRun) run(ctx context.Context, calls []tool.InnerCall) ([]tool.Inner, error) {
	r, out, refs := o.r, make([]tool.Inner, len(calls)), make([]log.CallRef, len(calls))
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, maxSideBySide)
	for i, c := range calls {
		if o.nth++; o.nth > r.cfg.Policy.Limits.Inner() {
			out[i] = tool.Inner{Outcome: log.OutcomeSkipped, Text: textTooManyInner}
			continue
		}
		refs[i] = log.CallRef{Answer: o.at.Answer, Block: o.at.Block, In: o.seq, Nth: o.nth}
		b := log.Block{Type: log.BlockToolCall, Tool: c.Tool, Args: string(c.Args)}
		t := r.tools[b.Tool]
		if t.effect == log.EffectRead {
			slots <- struct{}{}
		} else {
			wg.Wait()
		}
		seq, start, err := r.beginInner(ctx, &wg, refs[i], b)
		switch {
		case err != nil:
			return nil, err
		case start != nil:
			r.launch(ctx, &wg, slots, t, seq, start, b.Args)
		case t.effect == log.EffectRead:
			<-slots
		}
	}
	wg.Wait()
	if err := r.failure(); err != nil {
		return nil, err
	}
	for i, ref := range refs {
		if ref.In == 0 {
			continue
		}
		_, _, end := r.innerState(ref)
		if end == nil {
			return nil, errors.New("loop: an inner call has no end")
		}
		var err error
		if out[i], err = r.innerResult(ctx, end); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// beginInner brings an inner call to the point where it runs. start is nil if it is over. others are the calls in flight.
func (r *Run) beginInner(ctx context.Context, others *sync.WaitGroup, ref log.CallRef, b log.Block) (seq uint64, start *log.ToolStart, err error) {
	seq, start, end := r.innerState(ref)
	if start != nil && (start.Tool != b.Tool || start.Args != b.Args) {
		return 0, nil, errOtherCall
	}
	// A yes holds for the call that the person saw.
	if ask, _, _ := r.question(ref); ask != nil && !isAskFor(ask, b) {
		return 0, nil, errOtherCall
	}
	if end != nil {
		return 0, nil, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	t, known := r.tools[b.Tool]
	if start != nil {
		if !known || !r.mayGoOn(t, start.Effect, b) {
			return 0, nil, r.settle(ctx, t, startedCall{seq, start.Effect, start}, b.Args)
		}
		return seq, start, nil
	}
	if text := r.noInner(b, t, known); text != "" {
		return 0, nil, r.closeInner(ctx, &log.ToolEnd{For: &ref, Outcome: log.OutcomeSkipped}, text)
	}
	_, denied := r.prepare(ctx, t, b.Args)
	if denied == "" {
		if denied, err = r.permit(ctx, others, ref, b); err != nil {
			return 0, nil, err
		}
	}
	if denied == "" {
		if err := r.mayCall(); err != nil {
			return 0, nil, err
		}
		if seq, start, denied, err = r.begin(ctx, t, ref, b); err != nil {
			return 0, nil, err
		}
	}
	if denied != "" {
		return 0, nil, r.closeInner(ctx, &log.ToolEnd{For: &ref, Outcome: log.OutcomeDenied}, denied)
	}
	return seq, start, nil
}

// isAskFor says whether a question was asked for this very call.
func isAskFor(ask *log.Ask, b log.Block) bool {
	if ask.Tool != b.Tool {
		return false
	}
	if b.Tool != tool.AskName {
		return ask.Args == b.Args
	}
	question, err := tool.Ask{}.Question(jsontext.Value(b.Args))
	return err == nil && question == ask.Touches
}

// noInner says why a call cannot be an inner one.
func (r *Run) noInner(b log.Block, t knownTool, known bool) string {
	switch {
	case !known:
		return fmt.Sprintf(textNoTool, b.Tool)
	case t.effect == log.EffectOuter || slices.Contains(onlyOuter, b.Tool):
		return fmt.Sprintf(textOnlyOuter, b.Tool)
	case len(b.Args) > maxInnerArgs:
		return textLongArgs
	case !isObject(b.Args):
		return textNoObject
	}
	return ""
}

func (r *Run) closeInner(ctx context.Context, end *log.ToolEnd, text string) error {
	if err := r.setText(ctx, end, text); err != nil {
		return err
	}
	_, err := r.append(ctx, end)
	return err
}

// innerState gives what the log holds of an inner call.
func (r *Run) innerState(ref log.CallRef) (seq uint64, start *log.ToolStart, end *log.ToolEnd) {
	for _, e := range r.Entries() {
		switch body := e.Body.(type) {
		case *log.ToolStart:
			if body.For == ref {
				seq, start = e.Seq, body
			}
		case *log.ToolEnd:
			if start != nil && body.Start == seq || body.For != nil && *body.For == ref {
				end = body
			}
		}
	}
	return seq, start, end
}

// innerResult gives an outer call the whole text of a result, the same one each time.
func (r *Run) innerResult(ctx context.Context, end *log.ToolEnd) (tool.Inner, error) {
	got := tool.Inner{Outcome: end.Outcome, Text: end.Text}
	if end.Cut != nil {
		whole, err := r.cfg.Store.GetBlob(context.WithoutCancel(ctx), end.Cut.Blob, 0, -1)
		if err != nil {
			return tool.Inner{}, fmt.Errorf("loop: the result of an inner call: %w", err)
		}
		got.Text = strings.ToValidUTF8(string(whole), "\ufffd")
	}
	return got, nil
}

// closeOuter closes what is open inside an outer call, and none of it runs. text is for a call that never began.
func (r *Run) closeOuter(ctx context.Context, outer uint64, text string) error {
	var refs []log.CallRef
	for _, e := range r.Entries() {
		switch body := e.Body.(type) {
		case *log.Ask:
			if body.For.In == outer {
				refs = append(refs, body.For)
			}
		case *log.ToolStart:
			if body.For.In == outer {
				refs = append(refs, body.For)
			}
		}
	}
	for _, ref := range slices.Compact(refs) {
		var err error
		switch seq, start, end := r.innerState(ref); {
		case end != nil:
		case start != nil:
			err = r.lose(ctx, startedCall{seq, start.Effect, start})
		default:
			err = r.skip(ctx, ref, text)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
