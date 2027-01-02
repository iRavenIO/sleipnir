package log

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
)

// Kind says what an entry is. The list is closed.
type Kind string

const (
	KindStart      Kind = "start"
	KindUser       Kind = "user"
	KindModelStart Kind = "model_start"
	KindAssistant  Kind = "assistant"
	KindToolStart  Kind = "tool_start"
	KindToolEnd    Kind = "tool_end"
	KindAsk        Kind = "ask"
	KindAnswer     Kind = "answer"
	KindSignal     Kind = "signal"
	KindMark       Kind = "mark"
	KindRetry      Kind = "retry"
	KindWithhold   Kind = "withhold"
	KindCompact    Kind = "compact"
	KindModel      Kind = "model"
	KindGoOn       Kind = "go_on"
	KindInput      Kind = "input"
	KindResume     Kind = "resume"
	KindEnd        Kind = "end"
)

// Body is what an entry of one kind holds: a pointer to one of the structs of this file.
type Body interface {
	Kind() Kind
	// check refuses a body that has the right members with values that make no sense. seq is the number of its entry.
	check(seq uint64) error
}

func newBody(k Kind) (Body, error) {
	switch k {
	case KindStart:
		return new(Start), nil
	case KindUser:
		return new(User), nil
	case KindModelStart:
		return new(ModelStart), nil
	case KindAssistant:
		return new(Assistant), nil
	case KindToolStart:
		return new(ToolStart), nil
	case KindToolEnd:
		return new(ToolEnd), nil
	case KindAsk:
		return new(Ask), nil
	case KindAnswer:
		return new(Answer), nil
	case KindSignal:
		return new(Signal), nil
	case KindMark:
		return new(Mark), nil
	case KindRetry:
		return new(Retry), nil
	case KindWithhold:
		return new(Withhold), nil
	case KindCompact:
		return new(Compact), nil
	case KindModel:
		return new(Model), nil
	case KindInput:
		return new(Input), nil
	case KindGoOn:
		return new(GoOn), nil
	case KindResume:
		return new(Resume), nil
	case KindEnd:
		return new(End), nil
	}
	return nil, fmt.Errorf("unknown kind %.64q", string(k))
}

// Start is the first entry of a log and stands nowhere else. Everything the requests of the run are made of is named
// here by its SHA-256; the bytes are blobs.
type Start struct {
	Run       string  `json:"run"`
	Parent    *Parent `json:"parent,omitzero"`
	Program   string  `json:"program"`
	Fmt       int     `json:"fmt"`
	Model     string  `json:"model"`
	Door      string  `json:"door"`
	Window    int     `json:"window,omitzero"`
	Limits    Limits  `json:"limits"`
	Person    bool    `json:"person"`
	Processes bool    `json:"processes"`
	// System1 is Sleipnir's own text, System2 the texts of the caller in their order.
	System1 string    `json:"system1"`
	System2 []string  `json:"system2"`
	Tools   []ToolRef `json:"tools"`
	// Hidden are tools that the model does not read in its list but can look for.
	Hidden []ToolRef `json:"hidden,omitzero"`
	// Policies are the digests of the policy documents that the run was started with.
	Policies []string `json:"policies"`
	// Origin is why a program started the run, as that program says it.
	Origin *Origin `json:"origin,omitzero"`
	// Tags go with each call of a model, each as odin-tag-<name>.
	Tags map[string]string `json:"tags,omitzero"`
	// Marked says that the task itself comes from a stranger.
	Marked bool `json:"marked,omitzero"`
	// Inputs are texts of strangers that the run begins with. Each becomes an entry of its own.
	Inputs []ToolRef `json:"inputs,omitzero"`
	// Form is the digest of the JSON schema that the result has to fit. Without it the run ends with an answer.
	Form string `json:"form,omitzero"`
	// Facts is the digest of a JSON text that stands before the task.
	Facts string `json:"facts,omitzero"`
	// OnlyForm says that the run has no tool but the two ways out.
	OnlyForm bool `json:"only_form,omitzero"`
	// HoldsSchema says that the model can hold a JSON schema for its answer.
	HoldsSchema bool `json:"holds_schema,omitzero"`
}

// Origin is why a program started a run. Only its id is ever judged.
type Origin struct {
	ID          string `json:"id"`
	Schedule    string `json:"schedule,omitzero"`
	Version     int64  `json:"version,omitzero"`
	ConfirmedBy string `json:"confirmed_by,omitzero"`
	WhatSHA256  string `json:"what_sha256,omitzero"`
}

// Parent names the call that started this run as a subagent.
type Parent struct {
	Run   string `json:"run"`
	Seq   uint64 `json:"seq"`
	Depth int    `json:"depth"`
}

// Limits are the limits of a run. Turns count for each message of the person, the others for the whole run.
type Limits struct {
	Turns      int `json:"turns"`
	Minutes    int `json:"minutes"`
	ModelCalls int `json:"model_calls"`
}

// ToolRef names a tool and the SHA-256 of its definition.
type ToolRef struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

func (*Start) Kind() Kind { return KindStart }

func (b *Start) check(uint64) error {
	digests := slices.Concat([]string{b.System1}, b.System2, b.Policies)
	for _, d := range []string{b.Form, b.Facts} {
		if d != "" {
			digests = append(digests, d)
		}
	}
	for _, t := range slices.Concat(b.Tools, b.Hidden, b.Inputs) {
		if err := need("the name of a tool or an input", t.Name); err != nil {
			return err
		}
		digests = append(digests, t.SHA256)
	}
	for _, d := range digests {
		if err := checkDigest(d); err != nil {
			return err
		}
	}
	if p := b.Parent; p != nil {
		if err := checkID(RunPrefix, p.Run); err != nil {
			return err
		}
		if p.Seq == 0 || p.Depth < 1 {
			return errors.New("parent names no entry or no depth")
		}
	}
	if b.Limits.Turns < 1 || b.Limits.Minutes < 1 || b.Limits.ModelCalls < 1 {
		return errors.New("a limit is under 1")
	}
	if b.Fmt < 1 || b.Window < 0 {
		return errors.New("fmt is under 1, or window under 0")
	}
	return first(checkID(RunPrefix, b.Run), need("program", b.Program), need("model", b.Model), need("door", b.Door))
}

// User is a message of the person. Item is the item of the inbox it came from; the task of a new run may have none.
type User struct {
	Item string `json:"item,omitzero"`
	Text string `json:"text"`
}

func (*User) Kind() Kind { return KindUser }

func (b *User) check(uint64) error {
	return first(checkItem(b.Item), need("text", b.Text))
}

// ModelStart says that a model call is about to be sent. Call is its number in the count of the run.
type ModelStart struct {
	Call int `json:"call"`
}

func (*ModelStart) Kind() Kind { return KindModelStart }

func (b *ModelStart) check(uint64) error {
	if b.Call < 1 {
		return errors.New("call is under 1")
	}
	return nil
}

// Assistant is one whole answer of the model.
type Assistant struct {
	// Raw is the SHA-256 of the blob that holds the answer as the door gave it. A stream repeats itself many times
	// over, so it can be far longer than a line of the log. Blocks is the neutral copy, and a request needs no more.
	Raw         string  `json:"raw"`
	Blocks      []Block `json:"blocks"`
	Stop        Stop    `json:"stop"`
	Usage       Usage   `json:"usage"`
	CallID      string  `json:"call_id,omitzero"`
	ServedModel string  `json:"served_model,omitzero"`
}

// Stop says in neutral words why an answer ended. StopInvalid means that none of its tool calls may run.
type Stop string

const (
	StopDone    Stop = "done"
	StopTools   Stop = "tools"
	StopLength  Stop = "length"
	StopRefused Stop = "refused"
	StopWindow  Stop = "window"
	StopPaused  Stop = "paused"
	StopInvalid Stop = "invalid"
)

// Usage counts the tokens of one call as the provider reported them.
type Usage struct {
	Input      int `json:"input"`
	Output     int `json:"output"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`
}

// BlockType says what a block of an answer is.
type BlockType string

const (
	BlockText     BlockType = "text"
	BlockToolCall BlockType = "tool_call"
	BlockThinking BlockType = "thinking"
)

// Block is one block of an answer. A text has Text. A tool call has Call, Tool and Args. Thinking has only Opaque, the
// provider's own bytes, which go back unchanged. A text and a call have Opaque too when the provider wants more back
// than the neutral members say.
type Block struct {
	Type BlockType `json:"type"`
	Text string    `json:"text,omitzero"`
	// Call is the provider's id of a tool call. It is not unique, not even within one answer.
	Call string `json:"call,omitzero"`
	Tool string `json:"tool,omitzero"`
	// Args are the arguments of a tool call, byte for byte as the model wrote them. They need not be valid JSON.
	Args   string `json:"args,omitzero"`
	Opaque []byte `json:"opaque,omitempty"`
}

func (*Assistant) Kind() Kind { return KindAssistant }

func (b *Assistant) check(uint64) error {
	if err := checkDigest(b.Raw); err != nil {
		return err
	}
	for _, bl := range b.Blocks {
		text, call := bl.Text != "", bl.Call != "" || bl.Tool != "" || bl.Args != ""
		switch bl.Type {
		case BlockText:
			if call {
				return errors.New("a text block holds a call")
			}
		case BlockToolCall:
			if text {
				return errors.New("a tool call holds a text")
			}
			if err := first(need("blocks.call", bl.Call), need("blocks.tool", bl.Tool)); err != nil {
				return err
			}
		case BlockThinking:
			if text || call || len(bl.Opaque) == 0 {
				return errors.New("a thinking block holds opaque bytes and nothing else")
			}
		default:
			return fmt.Errorf("unknown block type %.64q", string(bl.Type))
		}
	}
	if u := b.Usage; u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheWrite < 0 {
		return errors.New("usage is under 0")
	}
	return oneOf("stop", b.Stop, StopDone, StopTools, StopLength, StopRefused, StopWindow, StopPaused, StopInvalid)
}

// Effect is the class of a tool. It decides what happens to a call that a crash cut off.
type Effect string

const (
	// EffectRead changes nothing. It may run again and beside others.
	EffectRead Effect = "read"
	// EffectRepeat changes something and carries its own guard, so a second run does what one run does.
	EffectRepeat Effect = "repeat"
	// EffectOnce is everything else. The runtime never runs such a call again by itself.
	EffectOnce Effect = "once"
	// EffectOuter does nothing itself and makes other calls, each with its own entries. It may run again. Only a tool of
	// this module has it.
	EffectOuter Effect = "outer"
)

// CallRef names a tool call of an answer by its place: the number of the Assistant entry and the index in its blocks,
// from 0. A provider's id can come twice, a place cannot.
//
// A call that another call makes is an inner one. It has the place of the outer call, and In and Nth beside it: the
// ToolStart of the outer call, and its own number among the inner calls, from 1.
type CallRef struct {
	Answer uint64 `json:"answer"`
	Block  int    `json:"block"`
	In     uint64 `json:"in,omitzero"`
	Nth    int    `json:"nth,omitzero"`
}

func (r CallRef) check(seq uint64) error {
	if r.Block < 0 {
		return errors.New("block is under 0")
	}
	if (r.In == 0) != (r.Nth == 0) || r.Nth < 0 {
		return errors.New("in and nth stand together")
	}
	if r.In != 0 {
		if err := earlier("in", r.In, seq); err != nil {
			return err
		}
	}
	return earlier("answer", r.Answer, seq)
}

// ToolStart is written before a tool runs. The name of the call is the run and the number of this entry.
type ToolStart struct {
	For  CallRef `json:"for"`
	Tool string  `json:"tool"`
	// Call is the provider's id of the call, only carried. An inner call has none.
	Call       string `json:"call"`
	Effect     Effect `json:"effect"`
	ArgsSHA256 string `json:"args_sha256"`
	// Args are the arguments of an inner call. Those of any other call stand in the answer.
	Args string `json:"args,omitzero"`
	// After is the SHA-256 of what the call will leave in place of Before, for a tool that writes files. Before is empty if
	// there was nothing; else it names the blob with the old content.
	Before string `json:"before,omitzero"`
	After  string `json:"after,omitzero"`
}

func (*ToolStart) Kind() Kind { return KindToolStart }

func (b *ToolStart) check(seq uint64) error {
	if b.Before != "" && b.After == "" {
		return errors.New("before stands without after")
	}
	for _, sum := range []string{b.Before, b.After} {
		if sum != "" {
			if err := checkDigest(sum); err != nil {
				return err
			}
		}
	}
	if b.For.In == 0 {
		if b.Args != "" {
			return errors.New("the arguments stand in the answer")
		}
		if err := need("call", b.Call); err != nil {
			return err
		}
	} else if sum := sha256.Sum256([]byte(b.Args)); b.Call != "" || b.Args == "" || b.ArgsSHA256 != hex.EncodeToString(sum[:]) || b.Effect == EffectOuter {
		return errors.New("an inner call has its arguments with their digest, no id, and is no outer one")
	}
	return first(b.For.check(seq), need("tool", b.Tool), checkDigest(b.ArgsSHA256),
		oneOf("effect", b.Effect, EffectRead, EffectRepeat, EffectOnce, EffectOuter))
}

// Outcome says how a tool call ended.
type Outcome string

const (
	OutcomeOK          Outcome = "ok"
	OutcomeError       Outcome = "error"
	OutcomeDenied      Outcome = "denied"
	OutcomeInterrupted Outcome = "interrupted"
	OutcomeSkipped     Outcome = "skipped"
	// OutcomeUnknown means that the call was started and nobody knows whether it took effect.
	OutcomeUnknown Outcome = "unknown"
)

// ToolEnd closes a tool call. A call that was started is named by Start, the number of its ToolStart. A call that was
// denied or skipped never started and is named by For, its place in the answer.
type ToolEnd struct {
	Start   uint64   `json:"start,omitzero"`
	For     *CallRef `json:"for,omitzero"`
	Outcome Outcome  `json:"outcome"`
	Text    string   `json:"text"`
	// Cut says that Text is only a part and where the whole result lies.
	Cut *Cut `json:"cut,omitzero"`
	// Changed says that Text is not what the tool gave, because the program that holds the run had a say in it.
	Changed Changed `json:"changed,omitzero"`
}

// Changed says what became of the result of a tool.
type Changed string

const (
	ChangedReplaced Changed = "replaced" // the program gave another text
	ChangedWithheld Changed = "withheld" // the program gave no answer, so nobody reads the result
)

// Cut names the blob of a result that was too large for its entry, and the size of the blob in bytes. The first Head
// bytes of ToolEnd.Text stand for the start of the result, the rest for its end. The text can be longer than the bytes
// it stands for, because it is always UTF-8 and a result need not be.
type Cut struct {
	Blob string `json:"blob"`
	Size int64  `json:"size"`
	Head int    `json:"head"`
}

func (*ToolEnd) Kind() Kind { return KindToolEnd }

func (b *ToolEnd) check(seq uint64) error {
	if err := oneOf("changed", b.Changed, "", ChangedReplaced, ChangedWithheld); err != nil {
		return err
	}
	switch b.Outcome {
	case OutcomeOK, OutcomeError, OutcomeInterrupted, OutcomeUnknown:
		if b.For != nil {
			return errors.New("a call that was started is named by start alone")
		}
		if err := earlier("start", b.Start, seq); err != nil {
			return err
		}
	case OutcomeDenied, OutcomeSkipped:
		if b.Start != 0 || b.For == nil {
			return errors.New("a call that never started is named by for alone")
		}
		if err := b.For.check(seq); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown outcome %.64q", string(b.Outcome))
	}
	if c := b.Cut; c != nil {
		if c.Head < 0 || c.Head > len(b.Text) || c.Size < 1 {
			return errors.New("the numbers of cut do not fit the text")
		}
		return checkDigest(c.Blob)
	}
	return nil
}

// Ask is a question to the person about one call, so a yes holds for that call and not for another that looks the same.
type Ask struct {
	Ask  string  `json:"ask"`
	For  CallRef `json:"for"`
	Tool string  `json:"tool"`
	// Touches says in one sentence what the call will touch. For a question of the model it is the question.
	Touches string `json:"touches"`
	Args    string `json:"args,omitzero"`
}

func (*Ask) Kind() Kind { return KindAsk }

func (b *Ask) check(seq uint64) error {
	return first(b.For.check(seq), checkID(AskPrefix, b.Ask), need("tool", b.Tool), need("touches", b.Touches))
}

// Verdict is the answer to a question.
type Verdict string

const (
	VerdictYes Verdict = "yes"
	// VerdictYesForRun holds for this run only.
	VerdictYesForRun Verdict = "yes_for_this_run"
	VerdictNo        Verdict = "no"
)

// AnsweredBy says who or what gave an answer.
type AnsweredBy string

const (
	// ByPerson is the only one that can say yes.
	ByPerson AnsweredBy = "person"
	// ByTimeout: nobody answered in time.
	ByTimeout AnsweredBy = "timeout"
	// ByLimit: the run has asked too often.
	ByLimit AnsweredBy = "limit"
	// ByNobody: no person is there.
	ByNobody AnsweredBy = "nobody"
)

// Answer is the answer to a question.
type Answer struct {
	Ask     string     `json:"ask"`
	Item    string     `json:"item,omitzero"`
	Verdict Verdict    `json:"verdict"`
	By      AnsweredBy `json:"by"`
	// Who is the person, when the caller knows it.
	Who string `json:"who,omitzero"`
	// Words are for the model.
	Words string `json:"words,omitzero"`
	// Ignored marks an answer that came after the first. It decides nothing.
	Ignored bool `json:"ignored,omitzero"`
}

func (*Answer) Kind() Kind { return KindAnswer }

func (b *Answer) check(uint64) error {
	if b.By != ByPerson && (b.Verdict != VerdictNo || b.Item != "" || b.Who != "" || b.Words != "" || b.Ignored) {
		return errors.New("only a person says yes, has words or is ignored")
	}
	return first(checkID(AskPrefix, b.Ask), checkItem(b.Item),
		oneOf("verdict", b.Verdict, VerdictYes, VerdictYesForRun, VerdictNo),
		oneOf("by", b.By, ByPerson, ByTimeout, ByLimit, ByNobody))
}

// SignalType is what the person wants of a run at work.
type SignalType string

const (
	// SignalInterrupt ends the step in flight and waits for a message.
	SignalInterrupt SignalType = "interrupt"
	// SignalStop ends the run.
	SignalStop SignalType = "stop"
)

// Signal is an interrupt or a stop from the inbox.
type Signal struct {
	Item   string     `json:"item,omitzero"`
	Signal SignalType `json:"signal"`
	Who    string     `json:"who,omitzero"`
}

func (*Signal) Kind() Kind { return KindSignal }

func (b *Signal) check(uint64) error {
	return first(checkItem(b.Item), oneOf("signal", b.Signal, SignalInterrupt, SignalStop))
}

// Mark says that text from outside has entered the run. Entry is the entry that brought it; a run that started marked
// has none.
type Mark struct {
	Entry uint64 `json:"entry,omitzero"`
	Cause string `json:"cause"`
}

func (*Mark) Kind() Kind { return KindMark }

func (b *Mark) check(seq uint64) error {
	if b.Entry != 0 {
		if err := earlier("entry", b.Entry, seq); err != nil {
			return err
		}
	}
	return need("cause", b.Cause)
}

// Pin says what becomes of the wish for the model that served before.
type Pin string

const (
	// PinReleased: the next call names no model, and the one that serves is the new pin.
	PinReleased Pin = "released"
	// PinRefused: the same, and the wish is not sent again in this run.
	PinRefused Pin = "refused"
)

// Retry says that the form of the request changes from here.
type Retry struct {
	Reason string `json:"reason"`
	// Fmt is the new number of the request form.
	Fmt int `json:"fmt,omitzero"`
	// DropSigned leaves the signed thinking blocks before this entry out of every later request.
	DropSigned bool `json:"drop_signed,omitzero"`
	Pin        Pin  `json:"pin,omitzero"`
}

func (*Retry) Kind() Kind { return KindRetry }

func (b *Retry) check(uint64) error {
	if b.Fmt < 0 {
		return errors.New("fmt is under 0")
	}
	return first(need("reason", b.Reason), oneOf("pin", b.Pin, "", PinReleased, PinRefused))
}

// Withhold names the entries whose content is replaced by a notice in every later request.
type Withhold struct {
	Entries []uint64 `json:"entries"`
}

func (*Withhold) Kind() Kind { return KindWithhold }

func (b *Withhold) check(seq uint64) error {
	if len(b.Entries) == 0 {
		return errors.New("entries is empty")
	}
	for i, e := range b.Entries {
		if err := earlier("entries", e, seq); err != nil {
			return err
		}
		if i > 0 && e <= b.Entries[i-1] {
			return errors.New("entries does not rise")
		}
	}
	return nil
}

// Compact replaces the entries From to To by a summary in every later request.
type Compact struct {
	From    uint64 `json:"from"`
	To      uint64 `json:"to"`
	Summary string `json:"summary"`
	// Reset says that the run begins a fresh talk: Summary is a note of the person or the caller, and it takes the place
	// of the task. Item is the item that brought it. In the inbox From and To are 0, and the holder fills them in.
	Reset bool   `json:"reset,omitzero"`
	Item  string `json:"item,omitzero"`
}

func (*Compact) Kind() Kind { return KindCompact }

func (b *Compact) check(seq uint64) error {
	if b.From == 0 || b.From > b.To {
		return errors.New("from and to are no range")
	}
	if b.Item != "" && !b.Reset {
		return errors.New("only a reset comes from an item")
	}
	return first(checkItem(b.Item), earlier("to", b.To, seq), need("summary", b.Summary))
}

// Model says that the run goes on with another model: from the next call of it until the next such entry. In the inbox a
// Door or a Window that is missing stays as it is. The holder fills them in, so an entry holds all three.
type Model struct {
	Model  string `json:"model"`
	Door   string `json:"door,omitzero"`
	Window int    `json:"window,omitzero"`
	Item   string `json:"item,omitzero"`
	// Tokens is about how large the first request to the new model is. None of it lies in the cache of a provider.
	Tokens int `json:"tokens,omitzero"`
	// Ignored marks a change that the policy or the program does not allow. The run goes on with the old model.
	Ignored bool `json:"ignored,omitzero"`
	// HoldsSchema says that the model can hold a JSON schema for its answer.
	HoldsSchema bool `json:"holds_schema,omitzero"`
}

func (*Model) Kind() Kind { return KindModel }

func (b *Model) check(uint64) error {
	if b.Window < 0 || b.Tokens < 0 {
		return errors.New("window or tokens is under 0")
	}
	return first(need("model", b.Model), checkItem(b.Item))
}

// GoOn says that the model had finished, and that the program that holds the run wants more. Text is its message to the
// model. NoAnswer says that the program was asked and gave no answer, and then the run ends.
type GoOn struct {
	Text     string `json:"text,omitzero"`
	NoAnswer bool   `json:"no_answer,omitzero"`
}

func (*GoOn) Kind() Kind { return KindGoOn }

func (b *GoOn) check(uint64) error {
	if b.NoAnswer == (b.Text != "") {
		return errors.New("it has a text, or there was no answer")
	}
	return nil
}

// Input is a text of a stranger that the run was begun with, such as that of an event. It is data and no message.
type Input struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

func (*Input) Kind() Kind { return KindInput }

func (b *Input) check(uint64) error { return first(need("name", b.Name), need("text", b.Text)) }

// Resume says that the run was taken up again. Open are the numbers of the entries that nothing had closed: calls of
// the model, calls of tools, questions.
type Resume struct {
	Program string   `json:"program"`
	Open    []uint64 `json:"open"`
	// OlderCopy says that this log is an older copy of itself.
	OlderCopy *OlderCopy `json:"older_copy,omitzero"`
	// Slept says that the process stood still for so many seconds and then went on. Nobody took the run up.
	Slept int64 `json:"slept,omitzero"`
}

// OlderCopy is what was known when a log turned out to be older than its run. Log is the last number of the log, Keeper
// the number that stood outside it, 0 when nobody there knew the run. Accepted says that a person goes on with the copy.
type OlderCopy struct {
	Log      uint64 `json:"log"`
	Keeper   uint64 `json:"keeper"`
	Accepted bool   `json:"accepted"`
}

func (*Resume) Kind() Kind { return KindResume }

func (b *Resume) check(seq uint64) error {
	for _, e := range b.Open {
		if err := earlier("open", e, seq); err != nil {
			return err
		}
	}
	if c := b.OlderCopy; c != nil {
		if b.Slept != 0 {
			return errors.New("a process that slept has no older copy")
		}
		if err := earlier("older_copy.log", c.Log, seq); err != nil {
			return err
		}
	}
	if b.Slept < 0 {
		return errors.New("slept is under 0")
	}
	return need("program", b.Program)
}

// Result says how a run ended.
type Result string

const (
	ResultCompleted Result = "completed"
	ResultFailed    Result = "failed"
	ResultStopped   Result = "stopped"
)

// End ends the run until a later User opens it again. Cause is a code, Sentence says the same to a person.
type End struct {
	Result   Result `json:"result"`
	Cause    string `json:"cause"`
	Sentence string `json:"sentence"`
	// Outcome is form or cannot for a run that has handed something in, and Value the digest of it.
	Outcome string `json:"outcome,omitzero"`
	Value   string `json:"value,omitzero"`
	// Tries is how often the run has tried to hand something in.
	Tries int `json:"tries,omitzero"`
}

// The outcomes of a run with a form.
const (
	OutcomeForm   = "form"
	OutcomeCannot = "cannot"
)

func (*End) Kind() Kind { return KindEnd }

func (b *End) check(uint64) error {
	err := first(oneOf("result", b.Result, ResultCompleted, ResultFailed, ResultStopped),
		need("cause", b.Cause), need("sentence", b.Sentence), oneOf("outcome", b.Outcome, "", OutcomeForm, OutcomeCannot))
	if err == nil && b.Outcome != "" {
		err = checkDigest(b.Value)
	}
	return err
}

// first gives the first error of a list.
func first(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func need(member, value string) error {
	if value == "" {
		return fmt.Errorf("%s is empty", member)
	}
	return nil
}

func checkItem(id string) error {
	if id == "" {
		return nil
	}
	return checkID(ItemPrefix, id)
}

func earlier(member string, n, seq uint64) error {
	if n == 0 || n >= seq {
		return fmt.Errorf("%s names entry %d, which is not before entry %d", member, n, seq)
	}
	return nil
}

func oneOf[T ~string](member string, value T, known ...T) error {
	if slices.Contains(known, value) {
		return nil
	}
	return fmt.Errorf("unknown %s %.64q", member, string(value))
}
