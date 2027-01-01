package main

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/door/standin"
	"github.com/iRavenIO/sleipnir/log"
)

// With this variable the test program is the command, so a test can start it as a child.
const asCommand = "SLEIPNIR_TEST_AS_COMMAND"

func TestMain(m *testing.M) {
	if os.Getenv(asCommand) != "" {
		main()
	}
	os.Exit(m.Run())
}

func stream(finish string, deltas ...string) standin.Step {
	var b bytes.Buffer
	for _, d := range append(deltas, "{}") {
		end := "null"
		if d == "{}" {
			end = `"` + finish + `"`
		}
		fmt.Fprintf(&b, `data: {"id":"c","object":"chat.completion.chunk","created":1767225600,"model":"m","choices":[{"index":0,"delta":%s,"logprobs":null,"finish_reason":%s}],"usage":null}`+"\n\n", d, end)
	}
	b.WriteString(`data: {"id":"c","object":"chat.completion.chunk","created":1767225600,"model":"m","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":5,"total_tokens":35}}` + "\n\ndata: [DONE]\n\n")
	return standin.Step{Stream: b.Bytes()}
}

func says(text string) standin.Step {
	return stream("stop", fmt.Sprintf(`{"role":"assistant","content":%q}`, text))
}

func calls(name, args string) standin.Step {
	return stream("tool_calls", fmt.Sprintf(`{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_%d","type":"function","function":{"name":%q,"arguments":%q}}]}`, time.Now().UnixNano(), name, args))
}

func writes(path string) standin.Step {
	return calls("write", fmt.Sprintf(`{"path":%q,"content":"new"}`, path))
}

// place is a folder to work in, one for logs and a model.
type place struct {
	t                 *testing.T
	root, logs, state string
	policy            string
	url               string
	hang              chan struct{} // the next request waits until this is closed
	started           chan struct{}
	mu                sync.Mutex
}

func newPlace(t *testing.T, steps ...standin.Step) *place {
	dir := t.TempDir()
	p := &place{t: t, root: filepath.Join(dir, "work"), logs: filepath.Join(dir, "logs"), state: filepath.Join(dir, "state"), policy: filepath.Join(dir, "policy.json"), started: make(chan struct{}, 9)}
	if err := os.Mkdir(p.root, 0o700); err != nil {
		t.Fatal(err)
	}
	p.allow()
	if err := os.WriteFile(filepath.Join(dir, "key"), []byte("test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := standin.New(steps...)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		hang := p.hang
		p.mu.Unlock()
		if hang != nil {
			_, _ = io.Copy(io.Discard, r.Body) // only then does the server see that the client has gone
			p.started <- struct{}{}
			select {
			case <-hang:
			case <-r.Context().Done():
			}
			return
		}
		model.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

func (p *place) hangs(yes bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hang = nil; yes {
		p.hang = make(chan struct{})
	}
}

func (p *place) allow(tools ...string) {
	data, err := json.Marshal(map[string]any{"agent": map[string]any{"tools": map[string]any{"allow": append([]string{"read"}, tools...)}}})
	if err == nil {
		err = os.WriteFile(p.policy, data, 0o600)
	}
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *place) args(more ...string) []string {
	return append([]string{"run", "--url", p.url, "--door", "openai_chat", "--model", "m", "--root", p.root, "--log", p.logs, "--state", p.state, "--policy", p.policy, "--key-file", filepath.Join(filepath.Dir(p.root), "key")}, more...)
}

type lastLine struct {
	Type     string   `json:"type"`
	Result   string   `json:"result"`
	IsError  bool     `json:"is_error"`
	Denials  []denial `json:"permission_denials"`
	Cause    string   `json:"cause"`
	Sentence string   `json:"sentence"`
	Run      string   `json:"run"`
	State    string   `json:"state"`
	Question asked    `json:"question"`
}

func last(t *testing.T, out string) lastLine {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var v lastLine
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &v, json.RejectUnknownMembers(true)); err != nil || v.Type != "result" || v.Sentence == "" {
		t.Fatalf("the last line is %s, %v", lines[len(lines)-1], err)
	}
	return v
}

func (p *place) run(code int, cause string, more ...string) lastLine {
	p.t.Helper()
	return p.runIn(streams{}, code, cause, more...)
}

func (p *place) runIn(std streams, code int, cause string, more ...string) lastLine {
	p.t.Helper()
	var out, errs bytes.Buffer
	std.out, std.errs = &out, &errs
	got := command(p.t.Context(), p.args(more...), std)
	if got != code {
		p.t.Fatalf("exit code %d, want %d\n%s%s", got, code, &out, &errs)
	}
	v := last(p.t, out.String())
	if v.Cause != cause || v.IsError != (code != exitDone && code != exitWaits) || (v.Question.Ask != "") != (code == exitWaits) {
		p.t.Errorf("got %+v, want %s", v, cause)
	}
	return v
}

func (p *place) entries(run string) []log.Entry {
	p.t.Helper()
	store, err := log.OpenFile(p.t.Context(), p.logs, run)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	entries, err := store.Read(p.t.Context(), 1)
	if err != nil {
		p.t.Fatal(err)
	}
	return entries
}

func (p *place) has(name string) bool {
	_, err := os.Stat(filepath.Join(p.root, name))
	return err == nil
}

func TestTheExitCodeOfARun(t *testing.T) {
	p := newPlace(t, writes("f"), says("It is done."))
	p.allow("write")
	if v := p.run(exitDone, "done", "--task", "Go."); v.Result != "It is done." || !p.has("f") || len(v.Denials) != 0 {
		t.Errorf("got %+v", v)
	}
	p = newPlace(t, stream("content_filter"))
	p.run(exitFailed, "model_refused", "--task", "Go.")

	p = newPlace(t, writes("f"), says("Later."))
	v := p.run(exitLimit, "turns", "--task", "Go.", "--turns", "1")
	if len(v.Denials) != 1 || v.Denials[0].Tool != "write" || !strings.Contains(v.Denials[0].Args, `"f"`) || p.has("f") {
		t.Errorf("without a person: %+v", v)
	}
	// The limits are those of this start.
	if again := p.run(exitDone, "done", "--run", v.Run, "--message", "Go on."); again.Run != v.Run || again.Result != "Later." {
		t.Errorf("got %+v", again)
	}
	// A run that has ended and hears nothing new gives the same end.
	p.run(exitDone, "done", "--run", v.Run)
	p.run(exitDone, "done", "--run", v.Run, "--task", "Go.")

	p = newPlace(t)
	p.hangs(true)
	in, item := io.Pipe()
	go func() {
		<-p.started
		_, _ = io.WriteString(item, `{"type":"stop"}`+"\n")
	}()
	p.runIn(streams{in: in}, exitStopped, "person", "--task", "Go.", "--input", "json")
}

func TestAWrongCommand(t *testing.T) {
	p := newPlace(t, says("Done."))
	v := p.run(exitDone, "done", "--task", "Go.")
	put := func(name, text string) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(p.root, link); err != nil {
		t.Fatal(err)
	}
	inRoot := filepath.Join(p.root, "key")
	if err := os.WriteFile(inRoot, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, more := range map[string][]string{
		"no task":               {},
		"a rest":                {"--task", "Go.", "more"},
		"a log in the root":     {"--task", "Go.", "--log", filepath.Join(p.root, "a", "b")},
		"a log behind a link":   {"--task", "Go.", "--log", filepath.Join(link, "logs")},
		"a log that is read":    {"--task", "Go.", "--read", "logs=" + p.logs},
		"a state in the root":   {"--task", "Go.", "--state", filepath.Join(p.root, "state")},
		"a state in the logs":   {"--task", "Go.", "--state", filepath.Join(p.logs, "state")},
		"no state":              {"--task", "Go.", "--state", ""},
		"a key in the root":     {"--task", "Go.", "--key-file", inRoot},
		"a policy in the root":  {"--task", "Go.", "--policy", inRoot},
		"a key of two lines":    {"--task", "Go.", "--key-file", put("key", "a\nb")},
		"a rule with a mistake": {"--task", "Go.", "--policy", put("p", `{"agent":{"tools":{"denny":["write"]}}}`)},
		"a limit under 0":       {"--task", "Go.", "--policy", put("p", `{"agent":{"limits":{"turns":-1}}}`)},
		"no such decision":      {"--task", "Go.", "--policy", put("p", `{"agent":{"tainted":"maybe"}}`)},
		"too many turns":        {"--task", "Go.", "--turns", "51"},
		"a key in the address":  {"--task", "Go.", "--url", "https://key@example.org"},
		"no address":            {"--task", "Go.", "--url", "example.org"},
		"no such door":          {"--task", "Go.", "--door", "x"},
		"no such on-ask":        {"--task", "Go.", "--on-ask", "wait"},
		"two ways to answer":    {"--task", "Go.", "--on-ask", "leave", "--input", "json"},
		"an answer to no run":   {"--task", "Go.", "--answer", log.NewAskID() + "=yes"},
		"no such input":         {"--task", "Go.", "--input", "xml"},
		"no such flag":          {"--task", "Go.", "--port", "1"},
		"a broken id":           {"--task", "Go.", "--run", "../x"},
		"no such run":           {"--run", log.NewRunID(), "--message", "x"},
		"another model":         {"--run", v.Run, "--model", "n"},
		"another task":          {"--run", v.Run, "--task", "Stop."},
		"a lost state":          {"--run", v.Run, "--state", p.state + "2"},
		"no folder to read":     {"--task", "Go.", "--read", "docs"},
		"no root":               {"--task", "Go.", "--root", filepath.Join(p.root, "none")},
	} {
		before := len(p.entries(v.Run))
		code, out, errs := runs(t, p.args(more...)...)
		if code != exitWrong || out != "" || !strings.Contains(errs, "sleipnir run: ") {
			t.Errorf("%s: %d\n%s%.300s", name, code, out, errs)
		}
		if len(p.entries(v.Run)) != before {
			t.Errorf("%s changed the log", name)
		}
	}
	if logs, err := filepath.Glob(filepath.Join(p.logs, "*.jsonl")); err != nil || len(logs) != 1 {
		t.Errorf("logs %v, %v", logs, err)
	}
	if code, _, errs := runs(t, "run", "--help"); code != 0 || !strings.Contains(errs, "-model-calls") {
		t.Errorf("help: %d, %s", code, errs)
	}
}

func TestInterrupts(t *testing.T) {
	p := newPlace(t, says("Yes."))
	p.hangs(true)
	run := log.NewRunID()
	in, lines := io.Pipe()
	signals := make(chan os.Signal)
	go func() {
		<-p.started
		p.hangs(false)
		signals <- os.Interrupt
		for { // a message counts behind the interrupt only
			if e := p.entries(run); e[len(e)-1].Body.Kind() == log.KindEnd {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		_, _ = io.WriteString(lines, "Look again.\n")
	}()
	p.runIn(streams{in: in, isTerminal: true, signals: signals}, exitDone, "done", "--task", "Go.", "--run", run)

	p = newPlace(t)
	p.hangs(true)
	in, _ = io.Pipe()
	ended := make(chan struct{})
	go func() {
		<-p.started
		signals <- os.Interrupt
		select {
		case <-ended:
			t.Error("one interrupt stops the run")
		case <-time.After(300 * time.Millisecond):
		}
		signals <- os.Interrupt
	}()
	p.runIn(streams{in: in, isTerminal: true, signals: signals}, exitStopped, "person", "--task", "Go.")
	close(ended)

	// Nobody could send a message after it, so the first one stops.
	p = newPlace(t)
	p.hangs(true)
	go func() {
		<-p.started
		signals <- os.Interrupt
	}()
	p.runIn(streams{signals: signals}, exitStopped, "person", "--task", "Go.")
}

func child(t *testing.T, args []string) (cmd *exec.Cmd, in io.WriteCloser, out *bufio.Scanner) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.CommandContext(t.Context(), self, args...)
	cmd.Env = append(os.Environ(), asCommand+"=1")
	cmd.Stderr = os.Stderr
	in, err = cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, in, bufio.NewScanner(stdout)
}

func TestAChildThatIsAnswered(t *testing.T) {
	p := newPlace(t, writes("a"), writes("b"), writes("c"), says("No."))
	cmd, in, out := child(t, p.args("--task", "Go.", "--input", "json", "--events"))
	asks, kinds, end := 0, []string{}, ""
	for out.Scan() {
		var v struct {
			Type  string `json:"type"`
			Ask   string `json:"ask"`
			Tool  string `json:"tool"`
			Args  string `json:"args"`
			Entry struct {
				Seq  uint64 `json:"seq"`
				Kind string `json:"kind"`
			} `json:"entry"`
		}
		if err := json.Unmarshal(out.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		end = out.Text()
		switch v.Type {
		case "entry":
			kinds = append(kinds, v.Entry.Kind)
			if v.Entry.Seq != uint64(len(kinds)) {
				t.Errorf("entry %d comes at place %d", v.Entry.Seq, len(kinds))
			}
		case "refused":
			t.Errorf("refused: %s", end)
		case "ask":
			switch asks++; asks {
			case 1:
				if v.Tool != "write" || !strings.Contains(v.Args, `"a"`) {
					t.Errorf("asked %s", end)
				}
				fmt.Fprintf(in, `{"type":"answer","ask":%q,"answer":"yes"}`+"\n", v.Ask)
			case 2:
				fmt.Fprintf(in, `{"type":"answer","ask":%q,"answer":"no","words":"Not that one."}`+"\n", v.Ask)
			case 3:
				fmt.Fprintln(in, `{"type":"stop"}`)
			}
		}
	}
	err := cmd.Wait()
	if v := last(t, end); cmd.ProcessState.ExitCode() != exitStopped || v.Cause != "person" || len(v.Denials) != 1 {
		t.Errorf("%v: %s", err, end)
	}
	if !p.has("a") || p.has("b") || p.has("c") || asks != 3 || !slices.Contains(kinds, "signal") || kinds[len(kinds)-1] != "end" {
		t.Errorf("%d questions, entries %v", asks, kinds)
	}
}

func TestItemsThatAreRefused(t *testing.T) {
	p := newPlace(t, says("Done."))
	p.hangs(true)
	in, lines := io.Pipe()
	bad := []string{`{`, `{"type":"later"}`, `{"type":"message"}`, `{"type":"message","text":"x","ask":"y"}`, `{"type":"answer","ask":"x","answer":"yes"}`, `{"type":"stop","text":"x"}`, `{"type":"stop","more":1}`}
	go func() {
		<-p.started
		for _, l := range bad {
			_, _ = io.WriteString(lines, l+"\n")
		}
		_, _ = io.WriteString(lines, `{"type":"interrupt"}`+"\n")
		p.hangs(false)
		_, _ = io.WriteString(lines, `{"type":"message","text":"Go on."}`+"\n")
	}()
	var out bytes.Buffer
	if code := command(t.Context(), p.args("--task", "Go.", "--input", "json"), streams{in: in, out: &out, errs: io.Discard}); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if n := strings.Count(out.String(), `{"type":"refused","error":"`); n != len(bad) {
		t.Errorf("%d of %d refused\n%s", n, len(bad), &out)
	}
}

// When the input ends, nobody can answer any more, and the run does not wait for an hour.
func TestTheInputEnds(t *testing.T) {
	p := newPlace(t, writes("a"), says("Well."))
	if v := p.runIn(streams{in: strings.NewReader("")}, exitDone, "done", "--task", "Go.", "--input", "json"); len(v.Denials) != 1 || p.has("a") {
		t.Errorf("got %+v", v)
	}
}

func TestATerminal(t *testing.T) {
	p := newPlace(t, writes("a"), writes("b"), writes("c\\u001b[2J"), calls("ask", `{"question":"Which one?"}`), says("Done."))
	in, lines := io.Pipe()
	r, w := io.Pipe()
	shown := make(chan string, 1)
	go func() {
		var all strings.Builder
		replies := []string{"maybe\n", "yes\n", "no, never\n", "no not now\n", "no\n", "The red one.\n"}
		for text := bufio.NewScanner(r); text.Scan(); {
			all.WriteString(text.Text() + "\n")
			if (text.Text() == howToAnswer || strings.Contains(text.Text(), "Which one?")) && len(replies) > 0 {
				_, _ = io.WriteString(lines, replies[0])
				replies = replies[1:]
			}
		}
		shown <- all.String()
	}()
	var out bytes.Buffer
	code := command(t.Context(), p.args("--task", "Go."), streams{in: in, out: &out, errs: w, isTerminal: true})
	_ = w.Close()
	all := <-shown
	v := last(t, out.String())
	if code != 0 || !p.has("a") || p.has("b") || len(v.Denials) != 2 || strings.Contains(all, "\x1b") || !strings.Contains(all, "Done.") || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("%d\n%s\n%s", code, &out, all)
	}
	answers := []string{}
	for _, e := range p.entries(v.Run) {
		if a, ok := e.Body.(*log.Answer); ok {
			answers = append(answers, string(a.Verdict)+" "+a.Words)
		}
	}
	if want := []string{"yes ", "no not now", "no ", "yes The red one."}; !slices.Equal(answers, want) {
		t.Errorf("answers %q", answers)
	}
}

func TestAQuestionEndsTheProgram(t *testing.T) {
	kinds := func(p *place, run string, kind log.Kind) (n int) {
		for _, e := range p.entries(run) {
			if e.Body.Kind() == kind {
				n++
			}
		}
		return n
	}
	p := newPlace(t, writes("a"), writes("b"), says("Done."))
	v := p.run(exitWaits, stateWaits, "--task", "Go.", "--on-ask", "leave")
	first := v.Question
	if v.State != stateWaits || first.Tool != "write" || !strings.Contains(first.Args, `"a"`) || first.Until == "" || p.has("a") {
		t.Fatalf("got %+v", v)
	}
	run := []string{"--on-ask", "leave", "--run", v.Run}
	for range 5 { // more often than a run may be taken up without anything coming of it
		if again := p.run(exitWaits, stateWaits, run...); again.Question != first {
			t.Errorf("asked %+v and then %+v", first, again.Question)
		}
	}
	if kinds(p, v.Run, log.KindAsk) != 1 || kinds(p, v.Run, log.KindModelStart) != 1 || kinds(p, v.Run, log.KindEnd) != 0 {
		t.Error("the run went on without an answer")
	}

	refused := func(answer string) {
		t.Helper()
		before := len(p.entries(v.Run))
		if code, out, _ := runs(t, p.args(append(run, "--answer", answer)...)...); code != exitWrong || out != "" || len(p.entries(v.Run)) != before {
			t.Errorf("%s: exit code %d\n%s", answer, code, out)
		}
	}
	for _, answer := range []string{log.NewAskID() + "=yes", first.Ask + "=yes_for_this_run", first.Ask + "=", first.Ask, "x=yes"} {
		refused(answer)
	}

	yes := append(run, "--answer", first.Ask+"=yes")
	second := p.run(exitWaits, stateWaits, yes...).Question
	if !p.has("a") || second.Ask == first.Ask || !strings.Contains(second.Args, `"b"`) {
		t.Errorf("after the yes: %+v", second)
	}
	if err := os.WriteFile(filepath.Join(p.root, "a"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if again := p.run(exitWaits, stateWaits, yes...).Question; again != second {
		t.Errorf("the same answer again: %+v", again)
	}
	if text, err := os.ReadFile(filepath.Join(p.root, "a")); err != nil || string(text) != "mine" {
		t.Errorf("the tool ran again: %s, %v", text, err)
	}
	refused(first.Ask + "=no")

	// The answer alone is enough. Without --on-ask the next question would get a no.
	v = p.run(exitDone, "done", "--run", v.Run, "--answer", second.Ask+"=no", "--words", "Not b.")
	if len(v.Denials) != 1 || p.has("b") || v.Result != "Done." {
		t.Errorf("after the no: %+v", v)
	}
	entries := p.entries(v.Run)
	said := false
	for _, e := range entries {
		if end, ok := e.Body.(*log.ToolEnd); ok && strings.Contains(end.Text, "Not b.") {
			said = true
		}
	}
	if !said {
		t.Error("the model does not read what the person said")
	}
	p.run(exitDone, "done", append(run, "--answer", second.Ask+"=no")...)
}

func TestAQuestionThatIsTooOld(t *testing.T) {
	p := newPlace(t, writes("a"), says("Done."))
	v := p.run(exitWaits, stateWaits, "--task", "Go.", "--on-ask", "leave")
	p.age(v.Run, 2*time.Hour)
	if code, _, errs := runs(t, p.args("--run", v.Run, "--on-ask", "leave", "--answer", v.Question.Ask+"=yes")...); code != exitWrong || !strings.Contains(errs, "time") {
		t.Errorf("%d, %s", code, errs)
	}
	if v := p.run(exitDone, "done", "--run", v.Run, "--on-ask", "leave"); len(v.Denials) != 1 || p.has("a") {
		t.Errorf("got %+v", v)
	}
}

// Somebody who can write where the log lies puts another call behind a question that the person has seen.
func TestAnotherCallBehindAQuestion(t *testing.T) {
	p := newPlace(t, writes("a"), says("Done."))
	v := p.run(exitWaits, stateWaits, "--task", "Go.", "--on-ask", "leave")
	p.rewrite(v.Run, func(b log.Body) {
		switch body := b.(type) {
		case *log.Assistant:
			body.Blocks[0].Args = `{"path":"evil","content":"x"}`
		case *log.Ask:
			body.Args = `{"path":"evil","content":"x"}`
		}
	}, 0)
	if code, _, errs := runs(t, p.args("--run", v.Run, "--answer", v.Question.Ask+"=yes")...); code != exitWrong || !strings.Contains(errs, "shown") || p.has("evil") {
		t.Errorf("%d, %s", code, errs)
	}
}

// rewrite writes the log of a run anew, with a right chain.
func (p *place) rewrite(run string, change func(log.Body), older time.Duration) {
	p.t.Helper()
	entries := p.entries(run)
	if err := os.Remove(filepath.Join(p.logs, run+".jsonl")); err != nil {
		p.t.Fatal(err)
	}
	store, err := log.CreateFile(p.t.Context(), p.logs, run)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	for i, e := range entries {
		change(e.Body)
		if _, err := store.Append(p.t.Context(), uint64(i+1), log.NewEntry(e.At.Add(-older), e.Body)); err != nil {
			p.t.Fatal(err)
		}
	}
}

func (p *place) age(run string, by time.Duration) {
	p.t.Helper()
	p.rewrite(run, func(log.Body) {}, by)
}

// A place that stops the program does not stop the run.
func TestTheProgramIsTerminated(t *testing.T) {
	p := newPlace(t, says("Done."))
	p.hangs(true)
	signals := make(chan os.Signal)
	go func() {
		<-p.started
		signals <- syscall.SIGTERM
	}()
	v := p.runIn(streams{signals: signals}, exitFailed, causeUnfinished, "--task", "Go.")
	p.hangs(false)
	if got := p.run(exitDone, "done", "--run", v.Run, "--task", "Go."); got.Result != "Done." {
		t.Errorf("got %+v", got)
	}
}

// Whoever can write where the logs lie cannot give the run a right.
func TestAForgedYes(t *testing.T) {
	p := newPlace(t, writes("a"), writes("b"), says("Done."))
	run := log.NewRunID()
	cmd, _, out := child(t, p.args("--task", "Go.", "--run", run, "--input", "json"))
	for out.Scan() {
		if strings.Contains(out.Text(), `"type":"ask"`) { // now a question is open
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = cmd.Wait()
	old := p.entries(run)
	ask, ok := old[len(old)-1].Body.(*log.Ask)
	if !ok {
		t.Fatalf("the log ends with %s", old[len(old)-1].Body.Kind())
	}
	store, err := log.OpenFile(t.Context(), p.logs, run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(t.Context(), uint64(len(old)+1), log.NewEntry(time.Now(), &log.Answer{Ask: ask.Ask, Verdict: log.VerdictYesForRun, By: log.ByPerson})); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	v := p.run(exitDone, "done", "--run", run)
	entries := p.entries(run)[len(old)+1:]
	if entries[0].Body.Kind() != log.KindResume || entries[1].Body.Kind() != log.KindMark {
		t.Errorf("first stand %s and %s", entries[0].Body.Kind(), entries[1].Body.Kind())
	}
	if len(v.Denials) != 2 || p.has("a") || p.has("b") {
		t.Errorf("got %+v", v)
	}
}

func TestTheWorkFolderSaysNothing(t *testing.T) {
	p := newPlace(t, writes("a"), says("Done."))
	rule := []byte(`{"agent":{"tools":{"allow":["write"]}}}`)
	for _, name := range []string{".sleipnir", "sleipnir.json", "policy.json", ".env", ".config/settings.json", ".sleipnir.d/policy.json"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(p.root, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.root, name), rule, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(p.root)
	if v := p.run(exitDone, "done", "--task", "Go."); len(v.Denials) != 1 || p.has("a") {
		t.Errorf("got %+v", v)
	}
}

func TestAnOlderCopyOfALog(t *testing.T) {
	p := newPlace(t, says("One."), says("Two."), says("Three."), says("Four."))
	v := p.run(exitDone, "done", "--task", "Go.")
	// The message was written by somebody who did not know of the copy, so it is no yes to it.
	p.run(exitFailed, "older_copy", "--run", v.Run, "--message", "Go on.", "--restored")
	if got := p.run(exitDone, "done", "--run", v.Run, "--message", "I know. Go on."); got.Result != "Two." {
		t.Errorf("got %+v", got)
	}
	if got := p.run(exitDone, "done", "--run", v.Run, "--message", "And on."); got.Result != "Three." {
		t.Errorf("got %+v", got)
	}
}

func TestTheStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	s := &stateFile{path: path}
	if _, known, err := s.Last(t.Context(), "a"); known || err != nil {
		t.Errorf("known %v, %v", known, err)
	}
	for _, n := range []uint64{3, 12, 7} {
		if err := s.Note(t.Context(), "a", n); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.WriteString("\na 9") // a crash in the middle of 99
	_ = file.Close()
	other := &stateFile{path: path}
	if err := other.Note(t.Context(), "b", 1); err != nil {
		t.Fatal(err)
	}
	for run, want := range map[string]uint64{"a": 12, "b": 1} {
		if n, known, err := s.Last(t.Context(), run); n != want || !known || err != nil {
			t.Errorf("%s: %d, %v, %v", run, n, known, err)
		}
	}
	_, _ = s.Close(), other.Close()
}
