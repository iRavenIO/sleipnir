package loop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
)

var update = flag.Bool("update", false, "write the files in testdata again")

const (
	testRun = "slr_01KDHZY0V0000000000000000A"
	testAsk = "sla_01KDHZY0V0000000000000000B"
)

// blobDir reads blobs from files that are named by their SHA-256.
type blobDir string

func (d blobDir) GetBlob(_ context.Context, sum string, offset, length int64) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(string(d), sum))
	if err == nil && (digest(data) != sum || offset != 0 || length != -1) {
		err = errors.New("not the blob that was asked for")
	}
	return data, err
}

type blobMap map[string][]byte

func (m blobMap) GetBlob(_ context.Context, sum string, _, _ int64) ([]byte, error) {
	if data, ok := m[sum]; ok {
		return data, nil
	}
	return nil, log.ErrNotFound
}

func (m blobMap) put(data string) string {
	sum := digest([]byte(data))
	m[sum] = []byte(data)
	return sum
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func testStart(t testing.TB, m blobMap, doorName string) *log.Start {
	system, err := SystemText(doorName)
	if err != nil {
		t.Fatal(err)
	}
	s := &log.Start{
		Run: testRun, Program: "0.0.0", Fmt: Fmt, Model: "small", Door: doorName,
		Limits: log.Limits{Turns: 50, Minutes: 30, ModelCalls: 300}, Person: true,
		System1: m.put(system), System2: []string{m.put("You help the team.\n"), m.put("Answer in short sentences.\n")},
	}
	for _, name := range []string{"clock", "send"} {
		def, err := json.Marshal(door.Tool{Name: name, Description: "The tool " + name + ".", Schema: jsontext.Value(`{"type":"object","properties":{}}`)})
		if err != nil {
			t.Fatal(err)
		}
		s.Tools = append(s.Tools, log.ToolRef{Name: name, SHA256: m.put(string(def))})
	}
	return s
}

func call(id, tool string) log.Block {
	return log.Block{Type: log.BlockToolCall, Call: id, Tool: tool, Args: `{"n": 1}`}
}

func text(s string) log.Block { return log.Block{Type: log.BlockText, Text: s} }

func answer(stop log.Stop, blocks ...log.Block) *log.Assistant {
	return &log.Assistant{Raw: digest([]byte("raw")), Blocks: blocks, Stop: stop}
}

func toolStart(answer uint64, block int, id string) *log.ToolStart {
	return &log.ToolStart{For: log.CallRef{Answer: answer, Block: block}, Tool: "clock", Call: id, Effect: log.EffectRead, ArgsSHA256: digest(nil)}
}

func toolEnd(start uint64, text string) *log.ToolEnd {
	return &log.ToolEnd{Start: start, Outcome: log.OutcomeOK, Text: text}
}

var thinking = log.Block{Type: log.BlockThinking, Opaque: []byte("signed")}

// scenarios are the logs of testdata. The numbers of the entries stand behind them where others name them.
func scenarios(t testing.TB, m blobMap) map[string][]log.Body {
	batch := []log.Body{
		testStart(t, m, "anthropic_messages"),
		&log.User{Text: "What time is it?\nTell Ada."},
		&log.ModelStart{Call: 1},
		answer(log.StopTools, thinking, text("I look."), call("a", "clock"), call("b", "clock"), call("a", "send")), // 4
		toolStart(4, 2, "a"), // 5
		toolStart(4, 3, "b"), // 6
		toolEnd(6, "ten"),    // 7, the second call ends first
		&log.User{Text: "And tell Grace."},
		&log.Mark{Entry: 7, Cause: "clock"},
		toolEnd(5, "nine"), // 10
		&log.Ask{Ask: testAsk, For: log.CallRef{Answer: 4, Block: 4}, Tool: "send", Touches: "It sends a letter."},
		&log.Answer{Ask: testAsk, Verdict: log.VerdictNo, By: log.ByPerson},
		&log.ToolEnd{For: &log.CallRef{Answer: 4, Block: 4}, Outcome: log.OutcomeDenied}, // 13
		&log.ModelStart{Call: 2},
		answer(log.StopDone, thinking, text("It is ten. I sent nothing.")), // 15
		&log.End{Result: log.ResultCompleted, Cause: "done", Sentence: "The work is done."},
		&log.User{Text: "Thank you."}, // 17
	}
	with := func(more ...log.Body) []log.Body { return append(append([]log.Body(nil), batch...), more...) }
	responses, chat := append([]log.Body(nil), batch...), append([]log.Body(nil), batch...)
	responses[0], chat[0] = testStart(t, m, "openai_responses"), testStart(t, m, "openai_chat")
	return map[string][]log.Body{
		"batch":           batch,
		"batch-responses": responses,
		"batch-chat":      chat,
		"crash": {
			testStart(t, m, "anthropic_messages"),
			&log.User{Text: "Send it."},
			&log.ModelStart{Call: 1},
			&log.Resume{Program: "0.0.0", Open: []uint64{3}},
			&log.ModelStart{Call: 2},
			answer(log.StopTools, call("a", "send")), // 6
			toolStart(6, 0, "a"),
			&log.Resume{Program: "0.0.0", Open: []uint64{7}},
			&log.ToolEnd{Start: 7, Outcome: log.OutcomeUnknown, Text: "Nobody knows."},
		},
		"cut": {
			testStart(t, m, "anthropic_messages"),
			&log.User{Text: "Read it."},
			answer(log.StopTools, call("a", "clock")),
			toolStart(3, 0, "a"),
			&log.ToolEnd{Start: 4, Outcome: log.OutcomeOK, Text: "begéend", Cut: &log.Cut{Blob: digest(nil), Size: 1 << 20, Head: 4}},
		},
		"retry": with(&log.Retry{Reason: "another model served", DropSigned: true}, answer(log.StopDone, thinking, text("Gladly.")), &log.User{Text: "Go on."}),
		"odd": {
			testStart(t, m, "anthropic_messages"),
			&log.User{Text: " \n"},
			answer(log.StopDone),
			answer(log.StopLength, text(""), text("\n\n"), text("Half")),
			answer(log.StopTools, thinking, text("\n\n"), thinking, text("\n\n"), call("a", "clock"), call("a_8_0", "clock")), // 5
			&log.ToolEnd{For: &log.CallRef{Answer: 5, Block: 5}, Outcome: log.OutcomeSkipped},
			&log.ToolEnd{For: &log.CallRef{Answer: 5, Block: 4}, Outcome: log.OutcomeSkipped},
			answer(log.StopTools, call("a", "clock")), // 8
			&log.ToolEnd{For: &log.CallRef{Answer: 8, Block: 0}, Outcome: log.OutcomeSkipped},
		},
		// Each change is written while the model answers a request in the old form.
		"in-flight": {
			testStart(t, m, "anthropic_messages"),
			&log.User{Text: "One."},
			&log.ModelStart{Call: 1},
			answer(log.StopDone, thinking, text("1")),
			&log.User{Text: "Two."}, // 5
			&log.ModelStart{Call: 2},
			&log.Retry{Reason: "another model served", DropSigned: true},
			answer(log.StopDone, thinking, text("2")),
			&log.User{Text: "Three."}, // 9
			&log.ModelStart{Call: 3},
			answer(log.StopDone, thinking, text("3")),
			&log.User{Text: "Four."}, // 12
			&log.ModelStart{Call: 4},
			&log.Withhold{Entries: []uint64{12}},
			answer(log.StopDone, thinking, text("4")),
			&log.User{Text: "Five."}, // 16
			&log.ModelStart{Call: 5},
			answer(log.StopDone, thinking, text("5")),
			&log.User{Text: "Six."}, // 19
			&log.ModelStart{Call: 6},
			&log.Compact{From: 2, To: 15, Summary: "They counted to four."},
			answer(log.StopDone, thinking, text("6")),
			&log.User{Text: "Seven."}, // 23
			&log.ModelStart{Call: 7},
			answer(log.StopDone, thinking, text("7")),
		},
		"withhold": with(&log.Withhold{Entries: []uint64{10, 17}}, answer(log.StopDone, text("I see.")), &log.User{Text: "Go on."}),
		"compact": with(
			&log.Compact{From: 2, To: 13, Summary: "The person asked for the time."}, // 18
			answer(log.StopDone, thinking, text("Gladly.")),
			&log.User{Text: "Go on."},
		),
		"compact-twice": with(
			&log.Compact{From: 2, To: 13, Summary: "The person asked for the time."},
			answer(log.StopDone, thinking, text("Gladly.")), // 19
			&log.User{Text: "Go on."},
			&log.Compact{From: 2, To: 17, Summary: "The person asked for the time and was glad."},
			answer(log.StopDone, thinking, text("I go on.")),
		),
	}
}

func makeLog(t testing.TB, bodies []log.Body) []byte {
	t.Helper()
	var chain log.Chain
	var out []byte
	for i, b := range bodies {
		data, _, err := chain.Line(log.NewEntry(time.Date(2026, 12, 28, 23, 59, i, 0, time.UTC), b))
		if err == nil {
			_, err = chain.Read(data)
		}
		if err != nil {
			t.Fatalf("entry %d: %v", i+1, err)
		}
		out = append(append(out, data...), '\n')
	}
	return out
}

func readLog(t testing.TB, data []byte) []log.Entry {
	t.Helper()
	r := log.NewReader(bytes.NewReader(data))
	var out []log.Entry
	for {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
}

func build(t testing.TB, entries []log.Entry, blobs Blobs) (*door.Request, []byte) {
	t.Helper()
	r, err := Messages(t.Context(), entries, blobs)
	if err != nil {
		t.Fatal(err)
	}
	data, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return r, data
}

func goldenLogs(t *testing.T) map[string][]log.Entry {
	t.Helper()
	if *update {
		m := blobMap{}
		for name, bodies := range scenarios(t, m) {
			data := makeLog(t, bodies)
			_, request := build(t, readLog(t, data), m)
			write(t, "testdata/"+name+".log", data)
			write(t, "testdata/"+name+".golden", request)
		}
		for sum, data := range m {
			write(t, "testdata/blobs/"+sum, data)
		}
	}
	files, err := filepath.Glob("testdata/*.log")
	if err != nil || len(files) != len(scenarios(t, blobMap{})) {
		t.Fatalf("%d logs in testdata, %v", len(files), err)
	}
	logs := map[string][]log.Entry{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		logs[strings.TrimSuffix(filepath.Base(f), ".log")] = readLog(t, data)
	}
	return logs
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGolden(t *testing.T) {
	for name, entries := range goldenLogs(t) {
		t.Run(name, func(t *testing.T) {
			_, got := build(t, entries, blobDir("testdata/blobs"))
			want, err := os.ReadFile("testdata/" + name + ".golden")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// An entry that is added only adds at the end, so a provider still knows the start of the request.
func TestTheOldRequestIsAPrefixOfTheNewOne(t *testing.T) {
	compared := 0
	for name, entries := range goldenLogs(t) {
		_, old := build(t, entries[:1], blobDir("testdata/blobs"))
		for n := 2; n <= len(entries); n++ {
			_, next := build(t, entries[:n], blobDir("testdata/blobs"))
			switch entries[n-1].Body.Kind() {
			case log.KindCompact, log.KindRetry, log.KindWithhold:
			default:
				compared++
				if !bytes.HasPrefix(next, old) {
					t.Errorf("%s: entry %d changed what stood before", name, n)
				}
			}
			old = next
		}
	}
	if compared < 100 {
		t.Errorf("only %d steps were compared", compared)
	}
}

func TestThreeMarksAtFixedPlaces(t *testing.T) {
	for name, entries := range goldenLogs(t) {
		for n := range entries {
			r, _ := build(t, entries[:n+1], blobDir("testdata/blobs"))
			last := len(r.Messages) - 1
			want := []door.Mark{
				{Part: door.PartTools, Index: 1},
				{Part: door.PartSystem2, Index: 1},
				{Part: door.PartMessages, Index: last, Block: len(r.Messages[last].Blocks) - 1},
			}
			if !reflect.DeepEqual(r.Marks, want) {
				t.Errorf("%s, %d entries: marks %v, want %v", name, n+1, r.Marks, want)
			}
		}
	}
}

func TestAMessageInsideABatchStandsBehindIt(t *testing.T) {
	entries := goldenLogs(t)["batch"]
	r, _ := build(t, entries[:14], blobDir("testdata/blobs"))
	want := door.Message{Role: door.RoleUser, Blocks: []door.Block{
		{Type: door.BlockToolResult, Call: "b", Text: "ten"},
		{Type: door.BlockToolResult, Call: "a", Text: "nine"},
		{Type: door.BlockToolResult, Call: "a_4_4", Text: "denied", IsError: true},
		{Type: door.BlockText, Text: "And tell Grace."},
	}}
	if got := r.Messages[len(r.Messages)-1]; !reflect.DeepEqual(got, want) || r.Open != 0 {
		t.Errorf("got %+v with %d open, want %+v", got, r.Open, want)
	}
	r, data := build(t, entries[:9], blobDir("testdata/blobs"))
	if r.Open != 2 || bytes.Contains(data, []byte("Grace")) {
		t.Errorf("inside the batch: %d open calls, request\n%s", r.Open, data)
	}
}

// Two calls share an id of the provider. Which one ended with what must be seen in the request.
func TestAResultReachesItsOwnCall(t *testing.T) {
	m := blobMap{}
	var got [2][]byte
	for i, order := range [2][2]uint64{{4, 5}, {5, 4}} {
		var r *door.Request
		r, got[i] = build(t, readLog(t, makeLog(t, []log.Body{
			testStart(t, m, "anthropic_messages"),
			&log.User{Text: "x"},
			answer(log.StopTools, call("a", "clock"), call("a", "send")),
			toolStart(3, 0, "a"),
			toolStart(3, 1, "a"),
			toolEnd(order[0], "X"),
			toolEnd(order[1], "Y"),
		})), m)
		calls, results := r.Messages[1].Blocks, r.Messages[2].Blocks
		if first := calls[order[0]-4].Call; results[0].Call != first || results[1].Call == first {
			t.Errorf("order %v: calls %+v, results %+v", order, calls, results)
		}
	}
	if bytes.Equal(got[0], got[1]) {
		t.Error("two logs that differ gave one request")
	}
}

func TestNoIDComesTwice(t *testing.T) {
	for name, entries := range goldenLogs(t) {
		r, _ := build(t, entries, blobDir("testdata/blobs"))
		calls, results := map[string]int{}, map[string]int{}
		for _, m := range r.Messages {
			for _, b := range m.Blocks {
				switch b.Type {
				case door.BlockToolCall:
					calls[b.Call]++
				case door.BlockToolResult:
					results[b.Call]++
				}
			}
		}
		for id, n := range calls {
			if n != 1 || results[id] != 1 {
				t.Errorf("%s: %q names %d calls and %d results", name, id, n, results[id])
			}
		}
		if len(calls) != len(results) {
			t.Errorf("%s: %d calls, %d results", name, len(calls), len(results))
		}
	}
}

// Thinking is bound to all that was sent before it. At every step each block that is sent must stand behind the request
// that it answered, and behind the same bytes of its own answer.
func TestThinkingStandsBehindWhatItWasMadeFrom(t *testing.T) {
	seen := 0
	for name, entries := range goldenLogs(t) {
		type origin struct{ request, before string }
		made := map[string]*origin{} // By the bytes of the block, which this test makes unique.
		var asked int                // The entry of the model call, or 0.
		for i, e := range entries {
			switch body := e.Body.(type) {
			case *log.ModelStart:
				asked = i
			case *log.Assistant:
				sent := i
				if asked != 0 {
					sent = asked
				}
				asked = 0
				_, request := build(t, entries[:sent], blobDir("testdata/blobs"))
				copied := *body
				copied.Blocks = append([]log.Block(nil), body.Blocks...)
				for j := range copied.Blocks {
					if copied.Blocks[j].Type == log.BlockThinking {
						copied.Blocks[j].Opaque = []byte{byte(len(made))}
						line, err := json.Marshal(door.Block{Type: door.BlockThinking, Opaque: copied.Blocks[j].Opaque})
						if err != nil {
							t.Fatal(err)
						}
						made[string(line)+"\n"] = &origin{request: string(request)}
					}
				}
				entries[i].Body = &copied
			}
			_, data := build(t, entries[:i+1], blobDir("testdata/blobs"))
			for line, before := range lines(data) {
				if !strings.HasPrefix(line, `{"type":"thinking"`) {
					continue
				}
				o := made[line]
				if o.before == "" {
					o.before = before
				}
				if !strings.HasPrefix(before, o.request) || before != o.before {
					t.Errorf("%s, entry %d: %s stands behind other bytes than those it was made from", name, i+1, line)
				}
				seen++
			}
		}
	}
	if seen < 20 {
		t.Errorf("only %d blocks of thinking were seen", seen)
	}
}

func TestAnotherFormTakesTheOldThinkingAway(t *testing.T) {
	m := blobMap{}
	start := testStart(t, m, "anthropic_messages")
	start.Fmt = Fmt + 1
	_, data := build(t, readLog(t, makeLog(t, []log.Body{
		start,
		&log.User{Text: "x"},
		answer(log.StopDone, thinking, text("old")),
		&log.Retry{Reason: "an older program", Fmt: Fmt},
		&log.User{Text: "y"},
		answer(log.StopDone, thinking, text("new")),
	})), m)
	if n := bytes.Count(data, []byte(`"thinking"`)); n != 1 || bytes.Index(data, []byte(`"thinking"`)) < bytes.Index(data, []byte(`"old"`)) {
		t.Errorf("%d blocks of thinking in\n%s", n, data)
	}
}

// lines gives each line with all that stands before it.
func lines(data []byte) map[string]string {
	out := map[string]string{}
	at := 0
	for line := range strings.Lines(string(data)) {
		out[line] = string(data[:at])
		at += len(line)
	}
	return out
}

func TestWhatNeverStandsInTheFixedParts(t *testing.T) {
	for name, entries := range goldenLogs(t) {
		_, data := build(t, entries, blobDir("testdata/blobs"))
		fixed, _, _ := bytes.Cut(data, []byte(`{"role":`))
		for _, word := range []string{"2026", testRun, "slr_"} {
			if bytes.Contains(fixed, []byte(word)) {
				t.Errorf("%s: %q stands before the messages", name, word)
			}
		}
	}
}

func TestMessagesRefuses(t *testing.T) {
	m := blobMap{}
	start := func(change func(*log.Start)) []log.Body {
		s := testStart(t, m, "anthropic_messages")
		change(s)
		return []log.Body{s}
	}
	good := testStart(t, m, "anthropic_messages")
	called := answer(log.StopTools, call("a", "send"))
	for name, bodies := range map[string][]log.Body{
		"a blob that is missing":        start(func(s *log.Start) { s.System1 = digest([]byte("x")) }),
		"a text that is not UTF-8":      start(func(s *log.Start) { s.System2 = []string{m.put("\xff")} }),
		"a tool under another name":     start(func(s *log.Start) { s.Tools[0].Name = "other" }),
		"a tool with an unknown member": start(func(s *log.Start) { s.Tools[0].SHA256 = m.put(`{"name":"clock","description":"","schema":{},"new":1}`) }),
		"a tool without a schema":       start(func(s *log.Start) { s.Tools[0].SHA256 = m.put(`{"name":"clock","description":""}`) }),
		"another request form":          start(func(s *log.Start) { s.Fmt = Fmt + 1 }),
		"a retry into another form":     {good, &log.Retry{Reason: "r", Fmt: Fmt + 1}},
	} {
		if r, err := Messages(t.Context(), readLog(t, makeLog(t, bodies)), m); err == nil || errors.Is(err, ErrLog) {
			t.Errorf("%s gave %+v, %v", name, r, err)
		}
	}
	for name, bodies := range map[string][]log.Body{
		"an answer while a call is open":   {good, called, answer(log.StopDone, text("x"))},
		"an answer to an older request":    {good, &log.ModelStart{Call: 1}, &log.User{Text: "x"}, answer(log.StopDone, text("x"))},
		"a start of no call":               {good, called, toolStart(2, 1, "a")},
		"a result that comes twice":        {good, called, toolStart(2, 0, "a"), toolEnd(3, "x"), toolEnd(3, "x")},
		"a result of what is no start":     {good, called, toolEnd(2, "x")},
		"a compaction of the start":        {good, &log.User{Text: "x"}, &log.Compact{From: 1, To: 2, Summary: "s"}},
		"a compaction that splits a batch": {good, called, toolStart(2, 0, "a"), toolEnd(3, "x"), &log.Compact{From: 2, To: 3, Summary: "s"}},
		"compactions that overlap":         {good, &log.User{Text: "x"}, &log.User{Text: "y"}, &log.User{Text: "z"}, &log.Compact{From: 2, To: 3, Summary: "s"}, &log.Compact{From: 3, To: 4, Summary: "s"}},
		"a model call that is withheld":    {good, &log.ModelStart{Call: 1}, &log.Withhold{Entries: []uint64{2}}},
	} {
		if r, err := Messages(t.Context(), readLog(t, makeLog(t, bodies)), m); !errors.Is(err, ErrLog) {
			t.Errorf("%s gave %+v, %v", name, r, err)
		}
	}
	if _, err := Messages(t.Context(), nil, m); !errors.Is(err, ErrLog) {
		t.Error("no entries gave a request")
	}
	if _, err := Messages(t.Context(), readLog(t, makeLog(t, []log.Body{good, &log.User{Text: "x"}}))[1:], m); !errors.Is(err, ErrLog) {
		t.Error("a log without its start gave a request")
	}
}

func TestSystemTextOfAnUnknownDoor(t *testing.T) {
	if _, err := SystemText("window"); err == nil {
		t.Error("an unknown door has a text")
	}
}
