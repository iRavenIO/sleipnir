// Package loop runs an agent: it asks a model, runs the tools that the model names, gives the results back and goes on
// until an answer names no tool. The log of the run is the only truth, and each request is built from it alone.
package loop

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

// Blobs gives the blobs that a log names. A log.Store is one.
type Blobs interface {
	GetBlob(ctx context.Context, sha256 string, offset, length int64) ([]byte, error)
}

// ErrLog says that the entries of a log contradict each other. Only the loop writes a log, so such a log is broken, and
// neither waiting nor another try will help.
var ErrLog = errors.New("the log contradicts itself")

const (
	withheld = "withheld by a guard"
	// blank stands for a message of the person that holds only white space, which a provider may refuse.
	blank = "(a message without words)"
	// cutOff stands behind an answer that was cut off and made no call. Without it the model would have nothing to answer.
	cutOff = "Your last answer did not come to its end. Go on from where it stopped, unless the next message says something else."
	// olderCopy stands where a person has accepted an older copy of the run.
	olderCopy = "This run goes on from an older copy. After it, at least one step was made that may have changed something, and it is not shown here. Check before you repeat a step."
)

// Messages builds the next request from the entries of a log, from the first one on, and their blobs. Nothing else goes
// into it: no clock, no setting, no text of the program. An entry that is added puts something at the end or nothing at
// all; only retry, withhold and compact change what stands before.
//
// While the calls of an answer are open, the messages of the person that came in between are left out, because a result
// must follow its call with nothing between. They stand behind the last result as soon as it is there.
//
// A provider binds the signed thinking of an answer to all that was sent before it, and refuses it when that has
// changed. So an entry that changes what stands before takes away the thinking behind the change that is older than
// itself. What comes later is bound to the new form and stays.
func Messages(ctx context.Context, entries []log.Entry, blobs Blobs) (*door.Request, error) {
	req, err := messages(ctx, entries, blobs, uint64(len(entries)), shapeWhole)
	if err != nil {
		return nil, err
	}
	return req, askInForm(ctx, req, entries, blobs)
}

// messages builds a request from the entries up to the number to. What later entries say about these holds all the same.
func messages(ctx context.Context, entries []log.Entry, blobs Blobs, to uint64, s shape) (*door.Request, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: it is empty", ErrLog)
	}
	start, ok := entries[0].Body.(*log.Start)
	if !ok {
		return nil, fmt.Errorf("%w: it does not begin with start", ErrLog)
	}
	b := &builder{calls: map[log.CallRef]string{}, used: map[string]bool{}, starts: map[uint64]log.CallRef{}, inner: map[uint64]bool{}, withheld: map[uint64]bool{}, shape: s}
	if s != shapeWhole {
		b.unsigned = append(b.unsigned, between{0, math.MaxUint64})
	}
	form, err := b.changes(entries, start.Fmt)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLog, err)
	}
	if form != Fmt {
		return nil, fmt.Errorf("the log asks for request form %d, this program builds form %d", form, Fmt)
	}
	if err := b.fixed(ctx, start, blobs); err != nil {
		return nil, err
	}
	b.add(door.RoleUser, door.Block{Type: door.BlockText, Text: "This run began on " + entries[0].At.UTC().Format("2006-01-02") + " (UTC)."})
	if start.Form != "" {
		b.add(door.RoleUser, door.Block{Type: door.BlockText, Text: textForm})
	}
	if start.Facts != "" {
		facts, err := blobs.GetBlob(ctx, start.Facts, 0, -1)
		if err != nil {
			return nil, err
		}
		b.add(door.RoleUser, door.Block{Type: door.BlockText, Text: factsHead + "\n" + string(facts)})
	}
	for _, e := range entries[1:max(to, 1)] {
		if err := b.entry(entries, e); err != nil {
			return nil, fmt.Errorf("%w: entry %d: %w", ErrLog, e.Seq, err)
		}
	}
	b.request.Open = len(b.calls)
	b.marks()
	return &b.request, nil
}

type builder struct {
	request door.Request
	shape   shape

	// What later entries change of earlier ones.
	withheld   map[uint64]bool
	unsigned   []between // Answers to requests from between these entries lose their signed thinking.
	compaction []compaction
	changed    uint64 // the last change of the model, or 0

	// calls are the open calls of the last answer with their ids in the request. starts are the calls that began.
	calls   map[log.CallRef]string
	used    map[string]bool
	starts  map[uint64]log.CallRef
	inner   map[uint64]bool // the starts of calls that another call makes
	waiting []string
	// asked is the entry of a model call that has no answer yet, or 0. late says that a message of the person came since.
	asked uint64
	late  bool
}

type between struct{ after, before uint64 }

// changes reads what retry, withhold and compact say about the entries before them, and gives the last request form.
func (b *builder) changes(entries []log.Entry, form int) (int, error) {
	for i, e := range entries {
		if e.Seq != uint64(i+1) {
			return 0, fmt.Errorf("entry %d stands at place %d", e.Seq, i+1)
		}
		switch body := e.Body.(type) {
		case *log.Retry:
			changed := body.Fmt != 0 && body.Fmt != form
			if changed {
				form = body.Fmt
			}
			if changed || body.DropSigned {
				b.unsigned = append(b.unsigned, between{0, e.Seq})
			}
		case *log.Model:
			if !body.Ignored {
				b.unsigned = append(b.unsigned, between{0, e.Seq})
				b.changed = e.Seq
			}
		case *log.Withhold:
			for _, n := range body.Entries {
				switch entries[n-1].Body.(type) {
				case *log.User, *log.ToolEnd:
					b.withheld[n] = true
				default:
					return 0, fmt.Errorf("entry %d withholds entry %d, which holds no message and no result", e.Seq, n)
				}
			}
			b.unsigned = append(b.unsigned, between{slices.Min(body.Entries), e.Seq})
		case *log.Compact:
			if err := b.compact(compaction{body, e.Seq}); err != nil {
				return 0, fmt.Errorf("entry %d: %w", e.Seq, err)
			}
			b.unsigned = append(b.unsigned, between{0, e.Seq})
		}
	}
	return form, nil
}

// compact adds a compaction. One that covers earlier ones takes their place.
func (b *builder) compact(c compaction) error {
	if c.From < 2 {
		return errors.New("a compaction covers the start")
	}
	kept := b.compaction[:0]
	for _, old := range b.compaction {
		switch {
		case c.From <= old.From && old.To <= c.To:
		case c.From > old.To:
			kept = append(kept, old)
		default:
			return errors.New("a compaction covers a part of an earlier one")
		}
	}
	b.compaction = append(kept, c)
	return nil
}

// fixed fills the parts that stay the same for the whole run.
func (b *builder) fixed(ctx context.Context, start *log.Start, blobs Blobs) error {
	text := func(sum string) (string, error) {
		data, err := blobs.GetBlob(ctx, sum, 0, -1)
		if err != nil {
			return "", err
		}
		if !utf8.Valid(data) {
			return "", fmt.Errorf("blob %s is not UTF-8", sum)
		}
		return string(data), nil
	}
	for _, ref := range start.Tools {
		data, err := text(ref.SHA256)
		if err != nil {
			return fmt.Errorf("tool %q: %w", ref.Name, err)
		}
		var t door.Tool
		if err := json.Unmarshal([]byte(data), &t, json.RejectUnknownMembers(true)); err != nil {
			return fmt.Errorf("tool %q: %w", ref.Name, err)
		}
		if t.Name != ref.Name || t.Schema.Kind() != '{' {
			return fmt.Errorf("tool %q: its definition has another name or no schema", ref.Name)
		}
		b.request.Tools = append(b.request.Tools, t)
	}
	var err error
	if b.request.System1, err = text(start.System1); err != nil {
		return err
	}
	for _, sum := range start.System2 {
		s, err := text(sum)
		if err != nil {
			return err
		}
		b.request.System2 = append(b.request.System2, s)
	}
	return nil
}

func (b *builder) entry(entries []log.Entry, e log.Entry) error {
	for _, c := range b.compaction {
		if e.Seq == c.From {
			if len(b.calls) > 0 {
				return errors.New("a compaction begins between a call and its result")
			}
			b.add(door.RoleUser, door.Block{Type: door.BlockText, Text: b.kept(entries, c)})
			text := summaryText(shorter(c.Summary, Current(entries).Window))
			if c.Reset {
				text = resetHead + "\n" + c.Summary
			}
			b.add(door.RoleUser, door.Block{Type: door.BlockText, Text: text})
		}
		if c.From <= e.Seq && e.Seq <= c.To {
			return nil
		}
	}
	if b.shape == shapeMessages && e.Body.Kind() != log.KindUser {
		return nil
	}
	switch body := e.Body.(type) {
	case *log.User:
		text := body.Text
		if b.withheld[e.Seq] {
			text = withheld
		} else if isBlank(text) {
			text = blank
		} else if b.shape == shapeMessages {
			text = bothEnds(e.Seq, text)
		}
		b.late = b.asked != 0
		b.waiting = append(b.waiting, text)
		b.release()
	case *log.Resume:
		if c := body.OlderCopy; c != nil && c.Accepted {
			// It stands in front of the message with which the person accepted the copy, and behind all that was sent.
			b.late = b.asked != 0
			b.waiting = append(b.waiting, olderCopy)
			b.release()
		}
	case *log.GoOn:
		if !body.NoAnswer {
			b.waiting = append(b.waiting, goOnHead+"\n"+body.Text)
			b.release()
		}
	case *log.Input:
		text, err := inputText(body)
		if err != nil {
			return err
		}
		b.waiting = append(b.waiting, text)
		b.release()
	case *log.ModelStart:
		b.asked, b.late = e.Seq, false
	case *log.Assistant:
		return b.answer(e.Seq, body)
	case *log.ToolStart:
		if body.For.In != 0 {
			b.inner[e.Seq] = true
			return nil
		}
		if _, open := b.calls[body.For]; !open {
			return errors.New("it starts a call that is not open")
		}
		b.starts[e.Seq] = body.For
	case *log.ToolEnd:
		if b.inner[body.Start] || body.For != nil && body.For.In != 0 {
			return nil // only the outer call reads it
		}
		return b.result(e.Seq, body)
	}
	return nil
}

func (b *builder) answer(seq uint64, a *log.Assistant) error {
	if len(b.calls) > 0 {
		return errors.New("an answer follows calls that have no result")
	}
	if b.late {
		return errors.New("an answer follows a message that its model call did not hold")
	}
	// Thinking is bound to the request it answers, so the place of the model call counts and not that of the answer.
	sent := seq
	if b.asked != 0 {
		sent = b.asked
	}
	b.asked = 0
	signed := !slices.ContainsFunc(b.unsigned, func(r between) bool { return r.after < sent && sent < r.before })
	for i, bl := range a.Blocks {
		switch bl.Type {
		case log.BlockText:
			// A provider may refuse a text without words. But thinking that follows in the same answer is bound to it.
			bound := signed && slices.ContainsFunc(a.Blocks[i+1:], func(later log.Block) bool { return later.Type == log.BlockThinking })
			if bound || !isBlank(bl.Text) {
				text := door.Block{Type: door.BlockText, Text: bl.Text, Answer: seq}
				if signed {
					text.Opaque = bl.Opaque
				}
				b.add(door.RoleAssistant, text)
			}
		case log.BlockThinking:
			if signed {
				b.add(door.RoleAssistant, door.Block{Type: door.BlockThinking, Opaque: bl.Opaque, Answer: seq})
			}
		case log.BlockToolCall:
			// A provider's id can come twice, and then nobody could tell whose result is whose. The first call keeps it.
			id := bl.Call
			if b.used[id] {
				id = fmt.Sprintf("%s_%d_%d", id, seq, i)
			}
			// Another provider may not take what this one made up as an id.
			if seq < b.changed && !toolName.MatchString(id) {
				id = fmt.Sprintf("call_%d_%d", seq, i)
			}
			for b.used[id] {
				id += "_"
			}
			b.used[id] = true
			b.calls[log.CallRef{Answer: seq, Block: i}] = id
			call := door.Block{Type: door.BlockToolCall, Call: id, Tool: bl.Tool, Args: bl.Args, Answer: seq}
			// The provider's own form holds the provider's id, and it may point to thinking that is gone.
			if signed && id == bl.Call {
				call.Opaque = bl.Opaque
			}
			b.add(door.RoleAssistant, call)
		default:
			return fmt.Errorf("block %d has the unknown type %q", i, bl.Type)
		}
	}
	if wasCut(a.Stop) && len(b.calls) == 0 {
		b.add(door.RoleUser, door.Block{Type: door.BlockText, Text: cutOff})
	}
	return nil
}

// result adds a result behind those that are there. The order is that of the log and not that of the calls, so a result
// that comes later never moves one that was sent.
func (b *builder) result(seq uint64, end *log.ToolEnd) error {
	var ref log.CallRef
	if end.For != nil {
		ref = *end.For
	} else {
		var ok bool
		if ref, ok = b.starts[end.Start]; !ok {
			return fmt.Errorf("it ends entry %d, which starts no call that is here", end.Start)
		}
	}
	call, open := b.calls[ref]
	if !open {
		return errors.New("it ends a call that is not open")
	}
	delete(b.calls, ref)
	bl := door.Block{Type: door.BlockToolResult, Call: call, Text: resultText(end), IsError: end.Outcome != log.OutcomeOK}
	if b.withheld[seq] {
		bl.Text = withheld
	}
	switch {
	case b.shape == shapeNoResults:
		bl.Text = resultGone
	case b.shape == shapeShortResults && len(bl.Text) > shortResult:
		bl.Text = clip(bl.Text, shortResult) + "\n" + "[The rest of this result was left out.]"
	}
	b.add(door.RoleUser, bl)
	b.release()
	return nil
}

func isBlank(s string) bool { return strings.TrimSpace(s) == "" }

func resultText(end *log.ToolEnd) string {
	if c := end.Cut; c != nil {
		// The cut may stand inside a letter, and half a letter is no UTF-8.
		head, tail := strings.ToValidUTF8(end.Text[:c.Head], "\ufffd"), strings.ToValidUTF8(end.Text[c.Head:], "\ufffd")
		return fmt.Sprintf("%s\n[The result is cut here. It has %d bytes. Read the rest with %s, ref %s.]\n%s", head, c.Size, tool.ReadResultName, c.Blob, tail)
	}
	if end.Text == "" && end.Outcome != log.OutcomeOK {
		return string(end.Outcome)
	}
	return end.Text
}

// release gives the messages of the person their place, unless a result must come first.
func (b *builder) release() {
	if len(b.calls) > 0 {
		return
	}
	for _, text := range b.waiting {
		b.add(door.RoleUser, door.Block{Type: door.BlockText, Text: text})
	}
	b.waiting = nil
}

func (b *builder) add(role door.Role, bl door.Block) {
	m := &b.request.Messages
	if n := len(*m); n == 0 || (*m)[n-1].Role != role {
		*m = append(*m, door.Message{Role: role})
	}
	last := &(*m)[len(*m)-1]
	last.Blocks = append(last.Blocks, bl)
}

// marks sets the three marks: behind the last tool, behind part two of the system text, on the last message. A part
// that is empty has none.
func (b *builder) marks() {
	r := &b.request
	if n := len(r.Tools); n > 0 {
		r.Marks = append(r.Marks, door.Mark{Part: door.PartTools, Index: n - 1})
	}
	if n := len(r.System2); n > 0 {
		r.Marks = append(r.Marks, door.Mark{Part: door.PartSystem2, Index: n - 1})
	}
	n := len(r.Messages) - 1
	r.Marks = append(r.Marks, door.Mark{Part: door.PartMessages, Index: n, Block: len(r.Messages[n].Blocks) - 1})
}
