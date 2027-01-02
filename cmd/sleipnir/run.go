package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/dial"
	"github.com/iRavenIO/sleipnir/tool/files"
	"github.com/iRavenIO/sleipnir/tool/host"
	"github.com/iRavenIO/sleipnir/tool/mcp"
	"github.com/iRavenIO/sleipnir/tool/script"
)

// The exit codes of run.
const (
	exitDone    = 0
	exitFailed  = 1
	exitWrong   = 2 // the command is wrong, and nothing began
	exitLimit   = 3
	exitStopped = 4 // a person stopped the run
	exitWaits   = 5 // a question waits, and the run with it
)

// causeUnfinished stands in the last line when the program stops and the run does not.
const causeUnfinished = "unfinished"

// What the last line says about the run.
const (
	stateEnded      = "ended"
	stateWaits      = "waits"
	stateUnfinished = "unfinished"
)

// wrong is a mistake in the command. Nothing has changed.
type wrong struct{ error }

// run starts one run or goes on with one, and comes back when it has ended.
func run(ctx context.Context, args []string, std streams) int {
	s, err := readFlags(args, std.in, std.errs)
	if errors.Is(err, flag.ErrHelp) {
		return exitDone
	}
	if err != nil {
		err = wrong{err}
	}
	var code int
	if err == nil {
		code, err = s.live(ctx, std)
	}
	if err != nil {
		_, _ = fmt.Fprintf(std.errs, "sleipnir run: %s\n", plain(err.Error()))
		if errors.As(err, &wrong{}) {
			return exitWrong
		}
		return exitFailed
	}
	return code
}

func (s *settings) live(ctx context.Context, std streams) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	root, err := files.Open(s.root, s.read)
	if err != nil {
		return 0, wrong{err}
	}
	defer func() { _ = root.Close() }()
	keeper := &stateFile{path: s.state}
	defer func() { _ = keeper.Close() }()
	store, old, err := s.openLog(ctx, keeper)
	if err != nil {
		return 0, err
	}
	defer func() { _ = store.Close() }()
	model, err := s.newDoor(s.door)
	if err != nil {
		return 0, wrong{err}
	}

	out := &show{out: std.out, errs: std.errs, events: s.events, asks: s.json, agent: s.agent, human: std.isTerminal && !s.json && !s.agent}
	hasPerson := s.json || std.isTerminal && !s.leave && !s.agent
	caller := &parent{show: out}
	d := &desk{ctx: ctx, show: out, host: caller, json: s.json, open: hasPerson, changed: make(chan struct{}, 1)}
	shown := &shownStore{Store: store, show: out}
	d.store = shown
	remote, err := s.remote(ctx, old, store, out.report)
	if err != nil {
		return 0, err
	}
	tools, err := s.withScript(slices.Concat(root.Tools(), host.Tools(s.host, caller.ask), remote), old)
	if err != nil {
		return 0, err
	}
	cfg := loop.Config{
		Store: shown, Keeper: keeper, Door: model, Doors: s.newDoor, Tools: tools, Subs: s.openSub, Points: caller.points(s.points), Policy: s.policy, Program: version, MaxTokens: s.maxTokens,
		Asker: func(ask log.Ask, until time.Time) {
			d.ask(ask, until)
			out.ask(ask, until)
		},
		Report: out.report, LeaveAtAsk: s.leave,
	}
	var r *loop.Run
	if len(old) == 0 {
		r, err = loop.Start(ctx, cfg, loop.Create{
			Run: s.run, Model: s.model, Door: s.door, System: s.system, Task: s.task, Limits: s.limits, Window: s.window,
			Person: hasPerson || s.leave, Policies: s.policies, Form: s.form, Facts: s.facts,
		})
	} else {
		// A person wrote the message, also when nobody is there to answer a question.
		opt := loop.ResumeOptions{Anew: &loop.Anew{Limits: s.limits, Person: hasPerson || s.leave || s.answer != nil || s.message != ""}}
		if s.restored {
			opt.RestoredBefore = time.Now()
		}
		r, err = loop.Resume(ctx, cfg, opt)
	}
	if err != nil {
		return 0, err
	}
	d.look, d.leave = r.Look, r.Leave
	finish := func(end *log.End, err error) int {
		value, wrongValue := handedIn(context.WithoutCancel(ctx), store, r.Entries(), end)
		if wrongValue != nil {
			_, _ = fmt.Fprintf(std.errs, "sleipnir run: %s\n", plain(wrongValue.Error()))
			err = errors.Join(err, wrongValue)
		}
		return out.result(s.run, r.Entries(), end, value, err)
	}

	if end := r.Ended(); end != nil && end.Cause == loop.CauseOlderCopy && !endedSo(old) {
		// Whoever wrote the message did not know that this is an older copy. So it is not taken for a yes to it.
		return finish(end, nil), nil
	}
	if s.answer != nil {
		if err := d.put(s.answer); err != nil {
			return 0, err
		}
	}
	if s.change != nil {
		if err := d.put(s.change); err != nil {
			return 0, err
		}
	}
	if s.message != "" {
		if err := d.put(&log.User{Text: s.message}); err != nil {
			return 0, err
		}
	}
	if hasPerson {
		go d.read(std.in)
	} else if !s.leave {
		r.Leave()
	}
	go func() {
		for {
			select {
			case sig := <-std.signals:
				if sig == syscall.SIGTERM { // the place stops the program, and the run can go on elsewhere
					cancel()
					return
				}
				d.press()
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		before := len(r.Entries())
		end, err := r.Go(ctx)
		if err == nil && (len(r.Entries()) > before || hasPerson) {
			var again bool
			if again, err = d.waits(); again {
				continue
			}
		}
		var waits *loop.Waits
		if errors.As(err, &waits) {
			err = keeper.NoteAsk(ctx, waits.Ask) // before anybody can answer
		}
		if err != nil {
			_, _ = fmt.Fprintf(std.errs, "sleipnir run: %s\n", plain(err.Error()))
		} else if waits != nil {
			err = waits
		}
		return finish(end, err), nil
	}
}

// remote gives the tools of the MCP servers. A run that goes on keeps those with which it began, and no server is asked.
func (s *settings) remote(ctx context.Context, old []log.Entry, store log.Store, report func(string)) ([]tool.Tool, error) {
	opt := mcp.Options{Client: (&dial.Dialer{}).Client(), Reads: s.policy.Reads, Report: report}
	if len(old) == 0 {
		return mcp.Open(ctx, s.mcp, opt)
	}
	start, ok := old[0].Body.(*log.Start)
	if !ok {
		return nil, loop.ErrLog
	}
	tools, err := mcp.Restore(ctx, start, store, s.mcp, opt)
	if err != nil {
		return nil, wrong{fmt.Errorf("--mcp: %w", err)}
	}
	return tools, nil
}

// withScript adds the tool that runs a program, if the policy allows it. A run that goes on keeps what it began with, and
// the loop denies the tool if the policy no longer allows it.
func (s *settings) withScript(tools []tool.Tool, old []log.Entry) ([]tool.Tool, error) {
	wanted := s.policy.Script
	if len(old) > 0 {
		start, ok := old[0].Body.(*log.Start)
		wanted = ok && slices.ContainsFunc(start.Tools, func(t log.ToolRef) bool { return t.Name == tool.ScriptName })
	}
	if !wanted {
		return tools, nil
	}
	program, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("the tool %s: %w", tool.ScriptName, err)
	}
	var names []string
	for _, t := range tools {
		if t.Effect() != log.EffectOuter {
			names = append(names, t.Name())
		}
	}
	return append(tools, script.New(program, names)), nil
}

// openSub opens the log of a subagent, which lies beside that of its run.
func (s *settings) openSub(ctx context.Context, run string) (log.Store, error) {
	store, err := log.OpenFile(ctx, s.logs, run)
	if errors.Is(err, fs.ErrNotExist) {
		store, err = log.CreateFile(ctx, s.logs, run)
	}
	if err != nil {
		return nil, err // and not a nil *log.FileStore in an interface
	}
	return store, nil
}

// openLog opens the log of the run, or makes an empty one. What the log says about the run must fit the flags.
func (s *settings) openLog(ctx context.Context, keeper *stateFile) (*log.FileStore, []log.Entry, error) {
	if s.run == "" {
		s.run = log.NewRunID()
	}
	store, err := log.OpenFile(ctx, s.logs, s.run)
	if errors.Is(err, fs.ErrNotExist) {
		if s.task == "" {
			return nil, nil, wrong{fmt.Errorf("there is no run %s in %s", s.run, s.logs)}
		}
		if err := os.MkdirAll(s.logs, 0o700); err != nil {
			return nil, nil, err
		}
		store, err = log.CreateFile(ctx, s.logs, s.run)
	}
	if err != nil {
		return nil, nil, err
	}
	entries, err := store.Read(ctx, 1)
	if err == nil {
		err = s.fits(entries)
	}
	if err == nil && s.answer != nil {
		err = s.fitsAnswer(ctx, entries, keeper)
	}
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return store, entries, nil
}

func (s *settings) fits(entries []log.Entry) error {
	if len(entries) == 0 {
		if strings.TrimSpace(s.task) == "" {
			return wrong{errors.New("this run has not begun, so it needs a task")}
		}
		if s.model == "" {
			return wrong{errors.New("this run has not begun, so it needs --model")}
		}
		s.door = cmp.Or(s.door, firstDoor)
		s.allowOwn()
		return nil
	}
	start, ok := entries[0].Body.(*log.Start)
	if !ok {
		return loop.ErrLog
	}
	if err := s.fitsModel(loop.Current(entries)); err != nil {
		return err
	}
	if err := errors.Join(s.fitsHost(start), s.fitsForm(start)); err != nil {
		return err
	}
	for _, e := range entries {
		if first, ok := e.Body.(*log.User); ok {
			if s.task != "" && s.task != first.Text {
				return wrong{errors.New("this run has another task. To tell it something, use --message")}
			}
			break
		}
	}
	if _, err := os.Stat(s.state); errors.Is(err, fs.ErrNotExist) && !s.restored {
		return wrong{fmt.Errorf("there is no file %s, so nobody can say whether this log is an older copy. If it is one, or the file is lost, add --restored", filepath.Clean(s.state))}
	}
	return nil
}

// fitsModel fills in what the flags do not say about the model. If they say something else than what the run has now, it
// is to change.
func (s *settings) fitsModel(now log.Model) error {
	next := log.Model{Model: cmp.Or(s.model, now.Model), Door: cmp.Or(s.door, now.Door), Window: cmp.Or(s.window, now.Window)}
	s.model, s.door, s.window = next.Model, next.Door, next.Window
	s.allowOwn()
	if next == now {
		return nil
	}
	if !s.policy.MayUse(s.model) {
		return wrong{fmt.Errorf("the policy does not allow the model %q", s.model)}
	}
	s.change = &next
	return nil
}

// allowOwn allows the model of the flags if the policy names none. Whoever gives the flags gives the policy too.
func (s *settings) allowOwn() {
	if s.policy.Model.Allow == nil {
		s.policy.Model.Allow = []string{s.model}
	}
}

// fitsHost checks that the tools of the host are those with which the run began. The model has read their descriptions.
func (s *settings) fitsHost(start *log.Start) error {
	now := map[string]string{}
	for _, t := range host.Tools(s.host, nil) {
		definition, err := loop.Definition(t)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(definition)
		now[t.Name()] = hex.EncodeToString(sum[:])
	}
	then := map[string]string{}
	for _, t := range start.Tools {
		if strings.HasPrefix(t.Name, host.Prefix) {
			then[t.Name] = t.SHA256
		}
	}
	if !maps.Equal(now, then) {
		return wrong{errors.New("this run began with other tools in --host-tools. It keeps them")}
	}
	return nil
}

// fitsAnswer checks that --answer is for a question that is open. An answer that the question has already is no mistake,
// because a parent may not know whether its last try came through. It is then left out.
func (s *settings) fitsAnswer(ctx context.Context, entries []log.Entry, keeper *stateFile) error {
	var ask *log.Ask
	var until time.Time
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.Ask:
			if body.Ask == s.answer.Ask {
				ask, until = body, e.At.Add(s.policy.Questions.Timeout())
			}
		case *log.Answer:
			if body.Ask != s.answer.Ask || body.Ignored {
				continue
			}
			if body.By == log.ByPerson && body.Verdict == s.answer.Verdict {
				s.answer = nil
				return nil
			}
			return wrong{errors.New("this question has another answer already")}
		case *log.ToolEnd:
			if ask != nil && body.For != nil && *body.For == ask.For {
				ask = nil
			}
		}
	}
	if ask == nil {
		return wrong{errors.New("no question with this id is open")}
	}
	if !time.Now().Before(until) {
		return wrong{errors.New("the time for an answer is over. Without --answer the run goes on with a no")}
	}
	switch known, err := keeper.HasAsk(ctx, *ask); {
	case err != nil:
		return err
	case !known:
		return wrong{errors.New("this is not the question that was shown. Start the run without --answer to see it")}
	}
	return nil
}

func endedSo(entries []log.Entry) bool {
	if len(entries) == 0 {
		return false
	}
	end, ok := entries[len(entries)-1].Body.(*log.End)
	return ok && end.Cause == loop.CauseOlderCopy
}

// shownStore shows each entry once it stands in the log.
type shownStore struct {
	log.Store
	show *show
}

func (s *shownStore) Append(ctx context.Context, expectSeq uint64, e log.Entry) (log.Entry, error) {
	e, err := s.Store.Append(ctx, expectSeq, e)
	if err == nil {
		s.show.entry(e)
	}
	return e, err
}

// show writes what the command tells. docs/events.md describes the lines.
type show struct {
	mu        sync.Mutex
	out, errs io.Writer
	events    bool // each entry is a line of the output
	asks      bool // so is each question
	human     bool // a person reads along at a terminal
	agent     bool // the output is the one document of agent.go

	closing sync.Mutex
	closed  bool           // the last line comes now
	refuses sync.WaitGroup // lines about the input that are on their way
}

func (s *show) line(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		s.say("an event was not written: " + err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.out.Write(append(data, '\n'))
}

func (s *show) say(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = fmt.Fprintln(s.errs, plain(text))
}

func (s *show) report(text string) { s.say("sleipnir run: " + text) }

// refused says that a line of the input was not taken. It does not wait for the reader of the output: that may be busy
// with writing the next line, and then both would wait for each other.
func (s *show) refused(err error) {
	s.closing.Lock()
	defer s.closing.Unlock()
	if !s.closed {
		s.refuses.Go(func() { s.sayRefused(err) })
	}
}

func (s *show) sayRefused(err error) {
	if s.asks {
		s.line(struct {
			Type  string `json:"type"`
			Error string `json:"error"`
		}{"refused", strings.ToValidUTF8(err.Error(), "\ufffd")})
		return
	}
	s.say(err.Error())
}

func (s *show) entry(e log.Entry) {
	if s.events {
		data, err := log.MarshalEntry(e)
		if err != nil {
			s.report("an entry was not shown: " + err.Error())
			return
		}
		s.line(struct {
			Type  string         `json:"type"`
			Entry jsontext.Value `json:"entry"`
		}{"entry", data})
		return
	}
	if !s.human {
		return
	}
	switch body := e.Body.(type) {
	case *log.Assistant:
		if text := textOf(body); text != "" {
			s.say(text)
		}
	case *log.ToolStart:
		s.say("[" + body.Tool + "]")
	}
}

// asked is a question as the output shows it.
type asked struct {
	Ask     string `json:"ask"`
	Tool    string `json:"tool"`
	Touches string `json:"touches"`
	Args    string `json:"args,omitzero"`
	Until   string `json:"until"`
}

func askedOf(a log.Ask, until time.Time) asked {
	return asked{a.Ask, a.Tool, a.Touches, a.Args, until.UTC().Format(time.RFC3339)}
}

func (s *show) ask(a log.Ask, until time.Time) {
	if s.events || s.asks {
		s.line(struct {
			Type string `json:"type"`
			asked
		}{"ask", askedOf(a, until)})
	}
	if s.human {
		text := "\nThe run asks: " + a.Touches
		if a.Args != "" {
			text += "\n  " + a.Tool + " " + a.Args + "\n" + howToAnswer
		}
		s.say(text)
	}
}

type denial struct {
	Entry uint64 `json:"entry"`
	Tool  string `json:"tool"`
	Args  string `json:"args"`
}

// result writes the last line and gives the exit code. Without an end the program stops and the run does not.
func (s *show) result(run string, entries []log.Entry, end *log.End, value jsontext.Value, err error) int {
	last := struct {
		Type     string   `json:"type"`
		Result   string   `json:"result"`
		IsError  bool     `json:"is_error"`
		Denials  []denial `json:"permission_denials"`
		Cause    string   `json:"cause"`
		Sentence string   `json:"sentence"`
		Run      string   `json:"run"`
		State    string   `json:"state"`
		Question *asked   `json:"question,omitzero"`
		// Outcome is for a run with a form that has handed in: form or cannot. The value stands under the same name.
		Outcome string         `json:"outcome,omitzero"`
		Form    jsontext.Value `json:"form,omitzero"`
		Cannot  jsontext.Value `json:"cannot,omitzero"`
	}{Type: "result", IsError: true, Denials: denials(entries), Cause: causeUnfinished, Run: run, State: stateUnfinished,
		Sentence: "The program stopped before the run ended. Start it again with --run to go on."}
	for _, e := range entries {
		if a, ok := e.Body.(*log.Assistant); ok {
			last.Result = textOf(a)
		}
	}
	s.closing.Lock()
	s.closed = true
	s.closing.Unlock()
	s.refuses.Wait()
	code := exitFailed
	var waits *loop.Waits
	if errors.As(err, &waits) {
		q := askedOf(waits.Ask, waits.Until)
		last.IsError, last.State, last.Cause, last.Question, code = false, stateWaits, stateWaits, &q, exitWaits
		last.Sentence = "The run waits for an answer. Start it again with --run and --answer to go on."
	}
	if err == nil && end != nil {
		last.State, last.Cause, last.Sentence = stateEnded, end.Cause, end.Sentence
		switch last.Outcome = end.Outcome; end.Outcome {
		case log.OutcomeForm:
			last.Form = value
		case log.OutcomeCannot:
			last.Cannot = value
		}
		switch {
		case end.Result == log.ResultCompleted:
			last.IsError, code = false, exitDone
		case end.Cause == loop.CausePerson:
			code = exitStopped
		case end.Result == log.ResultStopped:
			code = exitLimit
		}
	}
	if s.agent {
		if err != nil {
			end = nil
		}
		return s.handOver(entries, end, last.Result, value, last.Cause, last.Sentence)
	}
	s.line(last)
	return code
}

func textOf(a *log.Assistant) string {
	var parts []string
	for _, b := range a.Blocks {
		if b.Type == log.BlockText && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// denials gives the calls that did not run because a rule or a person said no.
func denials(entries []log.Entry) []denial {
	calls := map[log.CallRef]denial{}
	out := []denial{}
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.Assistant:
			for i, b := range body.Blocks {
				if b.Type == log.BlockToolCall {
					calls[log.CallRef{Answer: e.Seq, Block: i}] = denial{Tool: b.Tool, Args: b.Args}
				}
			}
		case *log.Ask:
			if body.For.In != 0 {
				calls[body.For] = denial{Tool: body.Tool, Args: body.Args}
			}
		case *log.ToolEnd:
			if body.Outcome == log.OutcomeDenied && body.For != nil {
				d := calls[*body.For]
				d.Entry = e.Seq
				out = append(out, d)
			}
		}
	}
	return out
}
