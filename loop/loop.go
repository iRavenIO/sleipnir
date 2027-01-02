package loop

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/form"
)

// Config is what a run needs from its caller. It is not kept in the log.
type Config struct {
	Store log.Store
	// Keeper is told that a call begins that must not run twice.
	Keeper log.HeadKeeper
	Door   door.Door
	// Doors gives a door by its name, for a run that changes to a model at another door. Without it every model has to
	// be at Door.
	Doors func(name string) (door.Door, error)
	Tools []tool.Tool
	// Subs opens the log of a subagent, and makes an empty one if there is none. If the store has a method Close, it is
	// called when the subagent has ended. Without Subs there is no tool agent.
	Subs func(ctx context.Context, run string) (log.Store, error)
	// Policy says what the run may do. Its zero value allows no model, and no tool without a question.
	Policy policy.Policy
	// Points are where this program has a say of its own.
	Points Points
	// Asker is told of each question to the person. It may be nil.
	Asker Asker
	// LeaveAtAsk makes Go come back with a *Waits when a question has no answer, in place of waiting for one.
	LeaveAtAsk bool
	// Program is the version of the program.
	Program string
	// MaxTokens is the most that one answer may hold.
	MaxTokens int
	// Emit hears the pieces of an answer as they come. It may be nil.
	Emit func(door.Event)
	// Report hears what went wrong and stands nowhere else: why a call was lost, or an item that nobody can read. It is
	// for the people who run the program. The text can hold anything, also a secret, so it reaches neither the model nor
	// the log. It may be nil, and it may be called from several goroutines.
	Report func(text string)
	// Now is time.Now unless a test sets it. It is called from several goroutines.
	Now func() time.Time

	parent *Run // the run that this one is a subagent of
}

// Create says what a new run is. All of it goes into the log.
type Create struct {
	// Run is the id that the store was made for.
	Run   string
	Model string
	// Door is the name of the door, such as anthropic_messages.
	Door string
	// System are the texts of the caller in their order.
	System []string
	// Task is the first message of the person.
	Task string
	// Limits are the limits of the run. A limit of 0 becomes 50 turns for each message, 30 minutes of running time or 300
	// model calls for the whole run. Those are also the most that a run can have.
	Limits log.Limits
	// Window is how many tokens the model can hold, or 0 if nobody knows. Without it the run is never made shorter.
	Window    int
	Person    bool
	Processes bool
	Policies  []string
	Parent    *log.Parent
	// Origin is why a program started the run.
	Origin *log.Origin
	// Tags go with each call of a model.
	Tags map[string]string
	// Marked starts the run as one that has read a stranger's text.
	Marked bool
	// Inputs are texts of strangers, such as that of the event that started the run. Each is data apart from the task, and a
	// run with one starts marked.
	Inputs []Input
	// Form is a JSON schema. With one the run ends only when the model hands in a value that fits it, or says that it cannot.
	Form []byte
	// Facts is a JSON text that stands before the task, as data.
	Facts []byte
	// OnlyForm gives the run no tool but the two ways out, and marks it from its start.
	OnlyForm bool
	// HoldsSchema says that the model can hold a JSON schema for its answer. Then a run with OnlyForm gives its result as an
	// answer in that schema and not by a call.
	HoldsSchema bool
}

// Run is a run that this process holds. It keeps the entries in memory and never reads the log again. Its methods must
// not be called from several goroutines at once, but for Look and Leave.
type Run struct {
	cfg      Config
	id       string
	now      log.Model // the model that the run asks now
	door     door.Door
	person   bool
	left     atomic.Bool // the person has gone
	doubts   bool        // the log is not trusted
	form     *form.Form  // what the run has to hand in, or nil
	onlyForm bool
	upTo     uint64 // how much of the log is not trusted
	limits   log.Limits
	tree     *tree
	depth    int           // how many runs stand above this one
	lent     chan struct{} // the slot of this subagent while it waits for one of its own. nil for a root
	restored time.Time     // ResumeOptions.RestoredBefore
	list     []tool.Tool   // the built-in tools, then those of the caller
	look     chan struct{}
	wake     chan struct{}   // like look, for a run that waits for an answer
	told     map[string]bool // the questions of which the Asker has heard
	// unreadable are the items of the inbox that were reported.
	unreadable map[string]bool
	tools      map[string]knownTool

	marking sync.Mutex // held while a mark is written

	mu      sync.Mutex
	entries []log.Entry
	read    time.Time // when the clock was read last
	slept   int64     // seconds that the process slept and that are not yet in the log
	asleep  bool      // whether it slept, also when nothing is to be written about it
	broken  error     // the first write that failed, after which nothing more is written
	items   map[string]bool
	calls   int // how many model calls have begun
}

// knownTool keeps the class of a tool as it was when the run began. Everything depends on it, so it cannot change.
type knownTool struct {
	tool.Tool
	effect log.Effect
}

// toolName is what each provider takes as the name of a tool.
var toolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func newRun(cfg Config, id string) (*Run, error) {
	if cfg.Store == nil || cfg.Keeper == nil || cfg.Door == nil || cfg.MaxTokens < 1 {
		return nil, errors.New("loop: a run needs a store, a keeper, a door and the most tokens of an answer")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Report == nil {
		cfg.Report = func(string) {}
	}
	r := &Run{cfg: cfg, id: id, door: cfg.Door, tools: map[string]knownTool{}, unreadable: map[string]bool{}, look: make(chan struct{}, 1), wake: make(chan struct{}, 1), told: map[string]bool{}, items: map[string]bool{}, read: cfg.Now().Round(0)}
	if cfg.parent != nil {
		r.tree, r.lent = cfg.parent.tree, make(chan struct{}, 1)
	} else {
		r.tree = &tree{root: r, slots: make(chan struct{}, cfg.Policy.Subagents.Most())}
	}
	r.list = []tool.Tool{tool.ReadResult{Get: r.readRef}, tool.Ask{Answer: r.contentAnswer}}
	if cfg.Subs != nil {
		r.list = append(r.list, tool.Agent{})
	}
	if err := r.know(append(r.list, cfg.Tools...)); err != nil {
		return nil, err
	}
	return r, nil
}

// know gives the run these tools and no others.
func (r *Run) know(list []tool.Tool) error {
	r.list, r.tools = list, map[string]knownTool{}
	for _, t := range r.list {
		name, effect := t.Name(), t.Effect()
		_, twice := r.tools[name]
		switch {
		case !toolName.MatchString(name):
			return fmt.Errorf("loop: no provider takes %.80q as the name of a tool", name)
		case twice:
			return fmt.Errorf("loop: two tools have the name %s", name)
		case effect == log.EffectOuter && !isOfThisModule(t):
			return fmt.Errorf("loop: tool %s cannot have the effect class outer", name)
		case !slices.Contains([]log.Effect{log.EffectRead, log.EffectRepeat, log.EffectOnce, log.EffectOuter}, effect):
			return fmt.Errorf("loop: tool %s has the unknown effect class %q", name, effect)
		case !isObject(string(t.Schema())):
			return fmt.Errorf("loop: the schema of tool %s is no JSON object", name)
		}
		r.tools[name] = knownTool{t, effect}
	}
	return nil
}

// Definition is a tool as the model reads it. Its SHA-256 stands in the start of a log.
func Definition(t tool.Tool) ([]byte, error) {
	return json.Marshal(door.Tool{Name: t.Name(), Description: t.Description(), Schema: t.Schema()})
}

// Start begins a new run. The task waits in the inbox before the log begins, so no crash can leave a run without it.
func Start(ctx context.Context, cfg Config, c Create) (*Run, error) {
	r, err := newRun(cfg, c.Run)
	if err != nil {
		return nil, err
	}
	switch entries, err := cfg.Store.Read(ctx, 1); {
	case err != nil:
		return nil, err
	case len(entries) > 0:
		return nil, fmt.Errorf("loop: the run has begun already: %w", log.ErrConflict)
	}
	// A crash right before the first entry leaves the number 1. A higher one says that calls were made.
	if kept, _, err := cfg.Keeper.Last(ctx, r.id); err != nil {
		return nil, fmt.Errorf("loop: the keeper: %w", err)
	} else if kept > 1 {
		return nil, ErrLogLost
	}
	if c.Limits, err = fillLimits(c.Limits); err != nil {
		return nil, err
	}
	c.Limits = r.lower(c.Limits)
	if c.Parent != nil {
		r.depth = c.Parent.Depth
	}
	if c.Window != 0 && c.Window < MinWindow {
		return nil, fmt.Errorf("loop: a run needs a window of at least %d tokens, not %d", MinWindow, c.Window)
	}
	if err := CheckInputs(c.Inputs); err != nil {
		return nil, err
	}
	if c.OnlyForm || len(c.Inputs) > 0 {
		c.Marked = true
	}
	if err := r.giveForm(c.Form, c.OnlyForm); err != nil {
		return nil, err
	}
	start := &log.Start{
		Run: c.Run, Parent: c.Parent, Program: cfg.Program, Fmt: Fmt, Model: c.Model, Door: c.Door, Window: c.Window,
		Limits: c.Limits, Person: c.Person, Processes: c.Processes, System2: []string{}, Tools: []log.ToolRef{},
		Policies: append([]string{}, c.Policies...), Origin: c.Origin, Tags: c.Tags, Marked: c.Marked, OnlyForm: c.OnlyForm, HoldsSchema: c.HoldsSchema,
	}
	text, err := SystemText(c.Door)
	if err != nil {
		return nil, err
	}
	if start.System1, err = cfg.Store.PutBlob(ctx, []byte(text)); err != nil {
		return nil, err
	}
	for _, kept := range []struct {
		text []byte
		sum  *string
	}{{c.Form, &start.Form}, {c.Facts, &start.Facts}} {
		if len(kept.text) > 0 {
			if *kept.sum, err = cfg.Store.PutBlob(ctx, kept.text); err != nil {
				return nil, err
			}
		}
	}
	for _, in := range c.Inputs {
		sum, err := cfg.Store.PutBlob(ctx, []byte(in.Text))
		if err != nil {
			return nil, err
		}
		start.Inputs = append(start.Inputs, log.ToolRef{Name: in.Name, SHA256: sum})
	}
	for _, s := range c.System {
		if !utf8.ValidString(s) {
			return nil, errors.New("loop: a system text is not UTF-8")
		}
		sum, err := cfg.Store.PutBlob(ctx, []byte(s))
		if err != nil {
			return nil, err
		}
		start.System2 = append(start.System2, sum)
	}
	for _, t := range r.list {
		if t.Name() == tool.AskName && !c.Person {
			continue
		}
		definition, err := Definition(t)
		if err != nil {
			return nil, err
		}
		sum, err := cfg.Store.PutBlob(ctx, definition)
		if err != nil {
			return nil, err
		}
		ref := log.ToolRef{Name: t.Name(), SHA256: sum}
		if h, ok := t.(tool.Hidden); ok && h.IsHidden() {
			start.Hidden = append(start.Hidden, ref)
		} else {
			start.Tools = append(start.Tools, ref)
		}
	}
	task, err := log.MarshalItem(&log.User{Text: c.Task})
	if err != nil {
		return nil, fmt.Errorf("loop: the task: %w", err)
	}
	// The task has the ULID of its run. So a second Start of the same run, as after a failure, brings no second task.
	if err := cfg.Store.PutItem(ctx, log.ItemPrefix+strings.TrimPrefix(c.Run, log.RunPrefix), task); err != nil {
		return nil, err
	}
	// The keeper hears of every run, and before the log begins. After it, a crash in between would leave a run that the
	// keeper does not know, and that is how an older copy looks.
	if err := cfg.Keeper.Note(ctx, r.id, 1); err != nil {
		return nil, fmt.Errorf("loop: the keeper: %w", err)
	}
	if _, err := r.append(ctx, start); err != nil {
		return nil, err
	}
	if cfg.Policy.Paths.AllStranger() {
		if err := r.mark(ctx, 0, causeStranger); err != nil {
			return nil, err
		}
	}
	if c.Marked {
		if err := r.mark(ctx, 0, causeOf(start)); err != nil {
			return nil, err
		}
	}
	r.person, r.limits, r.now = c.Person, c.Limits, Current(r.entries)
	return r, nil
}

// Entries gives the log so far.
func (r *Run) Entries() []log.Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.entries)
}

// failure gives the first write that failed, or nil.
func (r *Run) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.broken
}

// fail keeps a failure of the store, unless there is an earlier one.
func (r *Run) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.broken == nil {
		r.broken = err
	}
}

// append writes the next entry. After a failure nobody knows what the log holds, or somebody else holds the run. So the
// run writes nothing more, whoever asks. A write is not cut short when the context ends: what has happened must be kept.
func (r *Run) append(ctx context.Context, body log.Body) (log.Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.broken != nil {
		return log.Entry{}, r.broken
	}
	e, err := r.cfg.Store.Append(context.WithoutCancel(ctx), uint64(len(r.entries))+1, log.NewEntry(r.readClock(), body))
	if err != nil {
		r.broken = fmt.Errorf("loop: writing %s: %w", body.Kind(), err)
		return log.Entry{}, r.broken
	}
	r.remember(e)
	return e, nil
}

// remember takes an entry that stands in the log.
func (r *Run) remember(e log.Entry) {
	r.entries = append(r.entries, e)
	switch body := e.Body.(type) {
	case *log.ModelStart:
		r.calls++
	case *log.User:
		r.items[body.Item] = true
	case *log.Answer:
		r.items[body.Item] = true
	case *log.Signal:
		r.items[body.Item] = true
	case *log.Compact:
		r.items[body.Item] = true
	case *log.Model:
		r.items[body.Item] = true
	}
}
