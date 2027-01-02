package log

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testRun  = "slr_01KDHZY0V0000000000000000A"
	testAsk  = "sla_01KDHZY0V0000000000000000B"
	testItem = "sli_01KDHZY0V0000000000000000C"
)

var (
	testTime   = time.Date(2026, 12, 28, 10, 0, 0, 7e6, time.UTC)
	testDigest = strings.Repeat("0a", 32)
)

func testStart(run string) *Start {
	return &Start{
		Run: run, Program: "0.0.0", Fmt: 1, Model: "small", Door: "anthropic_messages", Window: 200_000,
		Limits: Limits{Turns: 50, Minutes: 30, ModelCalls: 300}, Person: true,
		System1: testDigest, System2: []string{testDigest}, Tools: []ToolRef{{"fetch", testDigest}}, Policies: []string{},
	}
}

// allKinds is a log that holds every kind and every member at least once.
func allKinds() []Body {
	child := testStart(testRun)
	child.Parent = &Parent{Run: testRun, Seq: 9, Depth: 1}
	child.Hidden = []ToolRef{{"mcp__a__b", testDigest}}
	return []Body{
		child,
		&User{Item: testItem, Text: "a task with \u2028, <b>, \x00 and \"quotes\""},
		&ModelStart{Call: 1},
		&Assistant{
			Raw: testDigest,
			Blocks: []Block{
				{Type: BlockThinking, Opaque: []byte{0, 1, 255}},
				{Type: BlockText, Text: "I look.", Opaque: []byte("{}")},
				{Type: BlockToolCall, Call: "toolu_01", Tool: "fetch", Args: `{"url": 1.0, broken`, Opaque: []byte("{}")},
			},
			Stop: StopTools, Usage: Usage{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 1 << 60}, CallID: "c", ServedModel: "m",
		},
		&Ask{Ask: testAsk, For: CallRef{Answer: 4, Block: 2}, Tool: "fetch", Touches: "It reads a page.", Args: "{}"},
		&Answer{Ask: testAsk, Item: testItem, Verdict: VerdictYesForRun, By: ByPerson, Who: "p", Words: "w"},
		&Answer{Ask: testAsk, Item: testItem, Verdict: VerdictNo, By: ByPerson, Ignored: true},
		&ToolStart{For: CallRef{Answer: 4, Block: 2}, Tool: "fetch", Call: "toolu_01", Effect: EffectRead, ArgsSHA256: testDigest, Before: testDigest, After: testDigest},
		&ToolEnd{Start: 8, Outcome: OutcomeOK, Text: "headtail", Cut: &Cut{Blob: testDigest, Size: 100, Head: 4}},
		&ToolEnd{For: &CallRef{Answer: 4, Block: 2}, Outcome: OutcomeDenied, Text: "no"},
		&Mark{Entry: 9, Cause: "fetch"},
		&Retry{Reason: "the model is gone", Fmt: 2, DropSigned: true, Pin: PinReleased},
		&Withhold{Entries: []uint64{2, 9}},
		&Compact{From: 2, To: 9, Summary: "s"},
		&Compact{From: 2, To: 9, Summary: "s", Reset: true, Item: testItem},
		&ToolEnd{Start: 8, Outcome: OutcomeOK, Text: "masked", Changed: ChangedReplaced},
		&Input{Name: "event", Text: "x"},
		&GoOn{Text: "Run the tests."},
		&GoOn{NoAnswer: true},
		&Model{Model: "large", Door: "openai_chat", Window: 200_000, Item: testItem, Tokens: 9, Ignored: true},
		&Resume{Program: "0.0.1", Open: []uint64{3}},
		&Resume{Program: "0.0.1", Open: []uint64{}, OlderCopy: &OlderCopy{Log: 9, Keeper: 1 << 60, Accepted: true}},
		&Resume{Program: "0.0.1", Open: []uint64{}, Slept: 61},
		&Signal{Item: testItem, Signal: SignalStop, Who: "p"},
		&End{Result: ResultStopped, Cause: "person", Sentence: "A person stopped the run."},
	}
}

func makeLog(t testing.TB, bodies ...Body) []byte {
	t.Helper()
	var chain Chain
	var out []byte
	for i, b := range bodies {
		data, _, err := chain.Line(NewEntry(testTime.Add(time.Duration(i)*time.Second), b))
		if err != nil {
			t.Fatalf("entry %d: %v", i+1, err)
		}
		if _, err := chain.Read(data); err != nil {
			t.Fatal(err)
		}
		out = append(append(out, data...), '\n')
	}
	return out
}

func readAll(data []byte) ([]Entry, error) {
	r := NewReader(bytes.NewReader(data))
	var out []Entry
	for {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, e)
	}
}

func TestEveryKindComesBackAsItWas(t *testing.T) {
	bodies := allKinds()
	seen := map[Kind]bool{}
	entries, err := readAll(makeLog(t, bodies...))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(bodies) {
		t.Fatalf("%d entries, want %d", len(entries), len(bodies))
	}
	for i, e := range entries {
		seen[e.Body.Kind()] = true
		if !reflect.DeepEqual(e.Body, bodies[i]) || e.Seq != uint64(i+1) || !e.At.Equal(testTime.Add(time.Duration(i)*time.Second)) {
			t.Errorf("entry %d came back as %+v", i+1, e)
		}
	}
	if len(seen) != 18 {
		t.Errorf("%d kinds were tried, there are 18", len(seen))
	}
}

func TestTheFormOfALine(t *testing.T) {
	data := makeLog(t, testStart(testRun), &User{Text: "hello"})
	lines := strings.SplitAfter(string(data), "\n")
	want := `{"v":1,"seq":1,"prev":"","at":"2026-12-28T10:00:00.007Z","kind":"start","body":{"run":"` + testRun + `","program":"0.0.0","fmt":1,"model":"small","door":"anthropic_messages","window":200000,"limits":{"turns":50,"minutes":30,"model_calls":300},"person":true,"processes":false,"system1":"` + testDigest + `","system2":["` + testDigest + `"],"tools":[{"name":"fetch","sha256":"` + testDigest + `"}],"policies":[]}}` + "\n"
	if lines[0] != want {
		t.Errorf("got  %swant %s", lines[0], want)
	}
	if want := `{"v":1,"seq":2,"prev":"` + sumOf(strings.TrimSuffix(lines[0], "\n")) + `","at":"2026-12-28T10:00:01.007Z","kind":"user","body":{"text":"hello"}}` + "\n"; lines[1] != want {
		t.Errorf("got  %swant %s", lines[1], want)
	}
}

func TestReaderRefuses(t *testing.T) {
	data := string(makeLog(t, testStart(testRun), &User{Text: "hello"}, &ToolStart{For: CallRef{Answer: 2, Block: 0}, Tool: "x", Call: "c", Effect: EffectOnce, ArgsSHA256: testDigest}, &ToolEnd{Start: 3, Outcome: OutcomeOK, Text: "t"}))
	lines := strings.SplitAfter(data, "\n")
	// Each case changes one line. A change in line n is found at line n, or in the chain at line n+1.
	for _, c := range []struct{ name, old, new, at string }{
		{"an unknown member", `"v":1,"seq":2`, `"v":1,"new":0,"seq":2`, "line 2"},
		{"an unknown member of a body", `{"text":"hello"}`, `{"text":"hello","new":0}`, "line 2"},
		{"an unknown kind", `"kind":"user"`, `"kind":"usher"`, "line 2"},
		{"an unknown version", `"v":1,"seq":2`, `"v":2,"seq":2`, "line 2"},
		{"no version", `"v":1,"seq":2`, `"seq":2`, "line 2"},
		{"a member that comes twice", `{"text":"hello"}`, `{"text":"hello","text":"hello"}`, "line 2"},
		{"a member in other letters", `{"text":"hello"}`, `{"Text":"hello"}`, "line 2"},
		{"a null", `"text":"t"}`, `"text":null}`, "line 4"},
		{"a missing member", `"processes":false,`, ``, "line 1"},
		{"a null for a member that may be missing", `"processes":false`, `"processes":false,"parent":null`, "line 1"},
		{"a missing prev", `"prev":"",`, ``, "line 1"},
		{"no body", `,"body":{"text":"hello"}`, ``, "line 2"},
		{"a body that is no object", `{"text":"hello"}`, `null`, "line 2"},
		{"a time with a zone", `:01.007Z`, `:01.007+00:00`, "line 2"},
		{"a time without milliseconds", `:01.007Z`, `:01Z`, "line 2"},
		{"a time with a comma", `:01.007Z`, `:01,007Z`, "line 2"},
		{"bytes behind the object", `{"text":"hello"}}`, `{"text":"hello"}}{}`, "line 2"},
		{"a carriage return", `{"text":"hello"}}`, `{"text":"hello"}}` + "\r", "line 2"},
		{"text that is not UTF-8", `hello`, "hell\xff", "line 2"},
		{"half a surrogate", `hello`, `\ud800`, "line 2"},
		{"a number too high", `"seq":2`, `"seq":3`, "line 2"},
		{"a number that comes again", `"seq":2`, `"seq":1`, "line 2"},
		{"a number with a fraction", `"seq":2`, `"seq":2.0`, "line 2"},
		{"another text", `hello`, `jello`, "line 3"},
		{"a space more", `{"text":"hello"}}`, `{"text":"hello" }}`, "line 3"},
		{"an unknown effect", `"once"`, `"never"`, "line 3"},
		{"an end before its start", `"start":3`, `"start":4`, "line 4"},
		{"an unknown outcome", `"outcome":"ok"`, `"outcome":"fine"`, "line 4"},
		{"a line that is no JSON", lines[1], "{hello}\n", "line 2"},
		{"an empty line", lines[1], "\n" + lines[1], "line 2"},
		{"a line that is gone", lines[1], "", "line 2"},
		{"a line that comes twice", lines[1], lines[1] + lines[1], "line 3"},
		{"a log without its start", lines[0], "", "line 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			changed := strings.Replace(data, c.old, c.new, 1)
			if changed == data {
				t.Fatal("the case changes nothing")
			}
			_, err := readAll([]byte(changed))
			if le, ok := errors.AsType[*LineError](err); !ok || !strings.HasSuffix("line "+fmt.Sprint(le.Line), c.at) {
				t.Errorf("got %v, want a refusal at %s", err, c.at)
			}
		})
	}
}

func TestStartStandsOnlyFirst(t *testing.T) {
	var chain Chain
	if _, _, err := chain.Line(NewEntry(testTime, &User{Text: "x"})); err == nil {
		t.Error("a log began without start")
	}
	first, _, err := chain.Line(NewEntry(testTime, testStart(testRun)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain.Read(first); err != nil {
		t.Fatal(err)
	}
	if _, _, err := chain.Line(NewEntry(testTime, testStart(testRun))); err == nil {
		t.Error("a second start was taken")
	}
}

// Whatever single byte of a line changes, the reader refuses the log, as long as a line follows.
func TestAnyChangedByteIsFound(t *testing.T) {
	data := makeLog(t, testStart(testRun), &User{Text: "hello"}, &ModelStart{Call: 1})
	last := bytes.LastIndexByte(data[:len(data)-1], '\n')
	for i := range data[:last+1] {
		for _, bit := range []byte{1, 32} {
			changed := bytes.Clone(data)
			changed[i] ^= bit
			if _, err := readAll(changed); err == nil {
				t.Fatalf("byte %d changed from %q to %q and nobody saw it", i, data[i], changed[i])
			}
		}
	}
}

func TestReaderSaysThatTheEndIsTorn(t *testing.T) {
	data := makeLog(t, testStart(testRun), &User{Text: "hello"})
	first := bytes.IndexByte(data, '\n') + 1
	for cut := range data {
		entries, err := readAll(data[:cut])
		want, whole := ErrTorn, 0
		if cut >= first {
			whole = 1
		}
		if cut == 0 || cut == first {
			want = nil
		}
		if !errors.Is(err, want) || len(entries) != whole {
			t.Fatalf("cut at %d: %d entries, %v", cut, len(entries), err)
		}
	}
}

func TestALineHasABound(t *testing.T) {
	long := io.MultiReader(strings.NewReader("{"), io.LimitReader(zeros{}, 1<<40))
	if _, err := NewReader(long).Next(); err == nil || errors.Is(err, ErrTorn) {
		t.Errorf("a line without end gave %v", err)
	}
	var chain Chain
	start := testStart(testRun)
	start.Model = strings.Repeat("m", MaxLine)
	if _, _, err := chain.Line(NewEntry(testTime, start)); err == nil {
		t.Error("a line over the bound was made")
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return copy(p, bytes.Repeat([]byte("0"), len(p))), nil }

func TestWriterRefusesWhatTheReaderWould(t *testing.T) {
	var chain Chain
	first, _, err := chain.Line(NewEntry(testTime, testStart(testRun)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain.Read(first); err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]Body{
		"no text":                        &User{},
		"text that is not UTF-8":         &User{Text: "\xff"},
		"an item that is a path":         &User{Text: "x", Item: "sli_../../../../etc/passwd000"},
		"an item in small letters":       &User{Text: "x", Item: strings.ToLower(testItem)},
		"call 0":                         &ModelStart{},
		"an unknown stop":                &Assistant{Stop: "tired"},
		"a text with a call":             &Assistant{Stop: StopDone, Blocks: []Block{{Type: BlockText, Text: "x", Call: "c"}}},
		"a call without a tool":          &Assistant{Stop: StopTools, Blocks: []Block{{Type: BlockToolCall, Call: "c"}}},
		"thinking without bytes":         &Assistant{Stop: StopDone, Blocks: []Block{{Type: BlockThinking}}},
		"a yes by timeout":               &Answer{Ask: testAsk, Verdict: VerdictYes, By: ByTimeout},
		"a denied call that was started": &ToolEnd{Start: 1, Outcome: OutcomeDenied},
		"an end of nothing":              &ToolEnd{Outcome: OutcomeOK},
		"a cut that does not fit":        &ToolEnd{Start: 1, Outcome: OutcomeOK, Text: "abc", Cut: &Cut{Blob: testDigest, Size: 9, Head: 4}},
		"a cut of nothing":               &ToolEnd{Start: 1, Outcome: OutcomeOK, Text: "abc", Cut: &Cut{Blob: testDigest}},
		"a denied call without a name":   &ToolEnd{Outcome: OutcomeDenied},
		"a denied call of a later entry": &ToolEnd{For: &CallRef{Answer: 2, Block: 0}, Outcome: OutcomeDenied},
		"before without after":           &ToolStart{For: CallRef{Answer: 1, Block: 0}, Tool: "x", Call: "c", Effect: EffectOnce, ArgsSHA256: testDigest, Before: testDigest},
		"after that is no digest":        &ToolStart{For: CallRef{Answer: 1, Block: 0}, Tool: "x", Call: "c", Effect: EffectOnce, ArgsSHA256: testDigest, After: "x"},
		"a call under block 0":           &ToolStart{For: CallRef{Answer: 1, Block: -1}, Tool: "x", Call: "c", Effect: EffectOnce, ArgsSHA256: testDigest},
		"a question about no call":       &Ask{Ask: testAsk, Tool: "x", Touches: "t"},
		"a mark by a later entry":        &Mark{Entry: 2, Cause: "fetch"},
		"an unknown pin":                 &Retry{Reason: "x", Pin: "lost"},
		"nothing withheld":               &Withhold{},
		"an item and no reset":           &Compact{From: 2, To: 2, Summary: "s", Item: testItem},
		"an unknown change":              &ToolEnd{Start: 1, Outcome: OutcomeOK, Changed: "other"},
		"an input without a name":        &Input{Text: "x"},
		"nothing to go on with":          &GoOn{},
		"a text and no answer":           &GoOn{Text: "x", NoAnswer: true},
		"a model without a name":         &Model{Door: "openai_chat"},
		"a window under 0":               &Model{Model: "m", Window: -1},
		"a range that is none":           &Compact{From: 2, To: 1, Summary: "s"},
		"an unknown result":              &End{Result: "fine", Cause: "c", Sentence: "s"},
	} {
		if _, _, err := chain.Line(NewEntry(testTime, b)); err == nil {
			t.Errorf("%s was written", name)
		}
	}
	if _, _, err := chain.Line(Entry{Body: &ModelStart{Call: 1}}); err == nil {
		t.Error("an entry without a time was written")
	}
	if chain.Next() != 2 {
		t.Error("a refused entry moved the chain")
	}
}

// A provider may give two calls of one answer the same id. Each entry about them still says which one it means.
func TestTwoCallsWithOneID(t *testing.T) {
	twice := Block{Type: BlockToolCall, Call: "c", Tool: "send", Args: "{}"}
	entries, err := readAll(makeLog(t, testStart(testRun),
		&Assistant{Raw: testDigest, Blocks: []Block{twice, twice}, Stop: StopTools},
		&Ask{Ask: testAsk, For: CallRef{Answer: 2, Block: 0}, Tool: "send", Touches: "It sends a letter."},
		&Answer{Ask: testAsk, Verdict: VerdictYes, By: ByPerson},
		&ToolStart{For: CallRef{Answer: 2, Block: 0}, Tool: "send", Call: "c", Effect: EffectOnce, ArgsSHA256: testDigest},
		&ToolEnd{For: &CallRef{Answer: 2, Block: 1}, Outcome: OutcomeDenied},
	))
	if err != nil {
		t.Fatal(err)
	}
	asked, started, denied := entries[2].Body.(*Ask).For, entries[4].Body.(*ToolStart).For, *entries[5].Body.(*ToolEnd).For
	if asked != started || started == denied {
		t.Errorf("asked %v, started %v, denied %v", asked, started, denied)
	}
}

// The text of a cut result is made UTF-8, so it can be longer than the whole result.
func TestACutResultOfBytesThatAreNoText(t *testing.T) {
	result := bytes.Repeat([]byte{0xff}, 17<<10)
	head, tail := strings.Repeat("\ufffd", 4<<10), strings.Repeat("\ufffd", 2<<10)
	end := &ToolEnd{Start: 1, Outcome: OutcomeOK, Text: head + tail, Cut: &Cut{Blob: testDigest, Size: int64(len(result)), Head: len(head)}}
	if len(end.Text) <= len(result) {
		t.Fatal("the case shows nothing")
	}
	makeLog(t, testStart(testRun), end)
}

func TestIDs(t *testing.T) {
	var made ulids
	clock := testTime
	last := ""
	for i := range 1000 {
		if i%10 == 0 {
			clock = clock.Add(time.Duration(i%30-10) * time.Millisecond)
		}
		id := made.next(clock)
		if err := checkID("", id); err != nil || id <= last {
			t.Fatalf("%s after %s: %v", id, last, err)
		}
		last = id
	}
	for _, id := range []string{NewRunID(), NewAskID(), NewItemID()} {
		if err := checkID(id[:4], id); err != nil {
			t.Error(err)
		}
	}
	if got := encodeULID([16]byte{0x01, 0x56, 0x3e, 0x3a, 0xb5, 0xd3, 0xd6, 0x76, 0x4c, 0x61, 0xef, 0xb9, 0x93, 0x02, 0xbd, 0x5b}); got != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("the example of the ULID specification gives %s", got)
	}
	for _, id := range []string{"", "slr_", testAsk, testRun + "0", testRun[:len(testRun)-1] + "/", "slr_8" + testRun[5:], "slr_01KDHZY0V0000000000000000I"} {
		if checkID(RunPrefix, id) == nil {
			t.Errorf("%q was taken as the id of a run", id)
		}
	}
}

// FuzzReader feeds whole logs. What is taken must come back the same after it is written again.
// innerLog has an outer call with three inner ones: one that runs, one that is asked for and runs, one that is denied.
func innerLog() []Body {
	in := func(n int) CallRef { return CallRef{Answer: 3, Block: 0, In: 4, Nth: n} }
	begin := func(n int) *ToolStart {
		return &ToolStart{For: in(n), Tool: "send", Effect: EffectOnce, Args: "{}", ArgsSHA256: "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"}
	}
	return []Body{
		testStart(testRun), &User{Text: "hello"},
		&Assistant{Raw: testDigest, Blocks: []Block{{Type: BlockToolCall, Call: "a", Tool: "script", Args: "{}"}}, Stop: StopTools},
		&ToolStart{For: CallRef{Answer: 3}, Tool: "script", Call: "a", Effect: EffectOuter, ArgsSHA256: testDigest},
		begin(1), &ToolEnd{Start: 5, Outcome: OutcomeOK, Text: "t"},
		&Ask{Ask: testAsk, For: in(2), Tool: "send", Touches: "It sends."}, &Answer{Ask: testAsk, Verdict: VerdictYes, By: ByPerson},
		begin(2), &ToolEnd{Start: 9, Outcome: OutcomeOK, Text: "t"}, // 10
		&ToolEnd{For: new(in(3)), Outcome: OutcomeDenied, Text: "no"},
		&ToolEnd{Start: 4, Outcome: OutcomeOK, Text: "t"},
	}
}

func TestInnerCalls(t *testing.T) {
	whole := innerLog()
	if _, err := readAll(makeLog(t, whole...)); err != nil {
		t.Fatal(err)
	}
	// Calls of the class read are open side by side, and end in any order.
	look := func(n int) *ToolStart {
		s := *whole[4].(*ToolStart)
		s.For.Nth, s.Effect = n, EffectRead
		return &s
	}
	beside := append(slices.Clone(whole[:4]), look(1), look(2), &ToolEnd{For: new(CallRef{Answer: 3, In: 4, Nth: 3}), Outcome: OutcomeDenied}, look(4),
		&ToolEnd{Start: 6, Outcome: OutcomeOK}, &ToolEnd{Start: 5, Outcome: OutcomeOK}, &ToolEnd{Start: 8, Outcome: OutcomeOK}, &ToolEnd{Start: 4, Outcome: OutcomeOK})
	if _, err := readAll(makeLog(t, beside...)); err != nil {
		t.Fatal(err)
	}
	in := func(ref CallRef) *ToolStart {
		s := *whole[4].(*ToolStart)
		s.For = ref
		return &s
	}
	at := CallRef{Answer: 3, In: 4, Nth: 1}
	changed := func(change func(*ToolStart)) *ToolStart { s := in(at); change(s); return s }
	for name, c := range map[string]struct {
		after int // how many entries of the log stand before it
		body  Body
		in    []Body // another log than the whole one
	}{
		"one that changes beside one that reads": {6, in(CallRef{Answer: 3, In: 4, Nth: 3}), beside},
		"a question beside one that reads":       {6, &Ask{Ask: testAsk, For: CallRef{Answer: 3, In: 4, Nth: 3}, Tool: "send", Touches: "It sends."}, beside},
		"the outer call ends before all reads":   {10, &ToolEnd{Start: 4, Outcome: OutcomeOK}, beside},
		"no outer call":                          {3, in(CallRef{Answer: 3, In: 2, Nth: 1}), nil},
		"an outer call that is over":             {12, in(CallRef{Answer: 3, In: 4, Nth: 4}), nil},
		"a gap":                                  {6, in(CallRef{Answer: 3, In: 4, Nth: 3}), nil},
		"the same number again":                  {6, in(at), nil},
		"another block":                          {4, in(CallRef{Answer: 3, Block: 1, In: 4, Nth: 1}), nil},
		"two at once":                            {5, in(CallRef{Answer: 3, In: 4, Nth: 2}), nil},
		"the outer call ends first":              {5, &ToolEnd{Start: 4, Outcome: OutcomeOK}, nil},
		"it ends before a question":              {7, &ToolEnd{Start: 4, Outcome: OutcomeOK}, nil},
		"the question is jumped over":            {7, in(CallRef{Answer: 3, In: 4, Nth: 3}), nil},
		"in without nth":                         {4, in(CallRef{Answer: 3, In: 4}), nil},
		"nth without in":                         {4, in(CallRef{Answer: 3, Nth: 1}), nil},
		"an inner outer call":                    {4, changed(func(s *ToolStart) { s.Effect = EffectOuter }), nil},
		"an id of the provider":                  {4, changed(func(s *ToolStart) { s.Call = "a" }), nil},
		"no arguments":                           {4, changed(func(s *ToolStart) { s.Args = "" }), nil},
		"other arguments":                        {4, changed(func(s *ToolStart) { s.Args = `{"a":1}` }), nil},
		"arguments of a call that is not":        {3, &ToolStart{For: CallRef{Answer: 3}, Tool: "x", Call: "a", Effect: EffectOnce, ArgsSHA256: testDigest, Args: "{}"}, nil},
	} {
		var chain Chain
		if c.in == nil {
			c.in = whole
		}
		for _, b := range c.in[:c.after] {
			data, _, err := chain.Line(NewEntry(testTime, b))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := chain.Read(data); err != nil {
				t.Fatal(err)
			}
		}
		before := chain
		if _, _, err := chain.Line(NewEntry(testTime, c.body)); err == nil {
			t.Errorf("%s was taken", name)
		}
		if !chain.Same(&before) || chain.outer != before.outer {
			t.Errorf("%s moved the chain", name)
		}
	}
}

func FuzzReader(f *testing.F) {
	f.Add(makeLog(f, innerLog()...))
	whole := makeLog(f, allKinds()...)
	f.Add(whole)
	f.Add(whole[:len(whole)-9])
	f.Add(makeLog(f, testStart(testRun), &User{Text: "hello"}))
	f.Add([]byte("{}\n"))
	f.Add([]byte("\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		entries, err := readAll(data)
		if err == nil && bytes.Count(data, []byte("\n")) != len(entries) {
			t.Fatalf("%d entries of %d lines", len(entries), bytes.Count(data, []byte("\n")))
		}
		var chain Chain
		for _, e := range entries {
			checkAgain(t, &chain, e)
		}
	})
}

// FuzzEntry feeds one line at the place where it belongs, so chance reaches the bodies and not only the chain.
func FuzzEntry(f *testing.F) {
	for i, b := range allKinds() {
		data, err := json2(b)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(uint8(i), string(b.Kind()), data)
	}
	f.Fuzz(func(t *testing.T, before uint8, kind, body string) {
		chain := Chain{last: uint64(before), prev: testDigest}
		if before == 0 {
			chain.prev = ""
		}
		data := fmt.Appendf(nil, `{"v":1,"seq":%d,"prev":"%s","at":"2026-12-28T10:00:00.007Z","kind":"%s","body":%s}`, chain.Next(), chain.prev, kind, body)
		place := chain
		e, err := chain.Read(data)
		if err != nil {
			if !chain.Same(&place) || chain.outer != place.outer {
				t.Fatal("a refused line moved the chain")
			}
			return
		}
		checkAgain(t, &place, e)
	})
}

func checkAgain(t *testing.T, chain *Chain, e Entry) {
	data, read, err := chain.Line(NewEntry(e.At, e.Body))
	if err != nil {
		t.Fatalf("read and then refused: %v", err)
	}
	if !reflect.DeepEqual(read.Body, e.Body) || !read.At.Equal(e.At) {
		t.Fatalf("%+v became %+v", e, read)
	}
	if _, err := chain.Read(data); err != nil {
		t.Fatal(err)
	}
}
