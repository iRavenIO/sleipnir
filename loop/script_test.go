package loop

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/script"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

func TestMain(m *testing.M) {
	script.Child()
	os.Exit(m.Run())
}

func program(source string) []fake.Step {
	args, err := json.Marshal(map[string]string{"source": source})
	if err != nil {
		panic(err)
	}
	return []fake.Step{say(log.StopTools, use("a", "script", string(args))), done}
}

func newScript(tools ...tool.Tool) []tool.Tool {
	names := []string{}
	for _, t := range tools {
		names = append(names, t.Name())
	}
	return append(tools, script.New(os.Args[0], names))
}

// The program dies at each write in turn. Every effect of a script comes once, and the script goes on with unknown for
// the call that was in flight.
func TestACrashAtEachWriteOfAScript(t *testing.T) {
	fifth := false                      // a death after the fifth call had done its work
	for k, died := 2, true; died; k++ { // each write twice: it is lost, and only the word about it is lost
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		w := newWorld(t, program("print([send(n=i).unknown for i in range(6)])"), newScript(send)...)
		w.policy.Script = true
		died = w.live(k/2, k%2 == 0)
		before := len(send.Calls())
		w.live(0, false)
		seen := map[string]int{}
		for _, c := range send.Calls() {
			if seen[string(c.Args)]++; seen[string(c.Args)] > 1 {
				t.Errorf("write %d: %s was sent twice", k, c.Args)
			}
		}
		text := all(w.request())
		unknown := strings.Count(text, "True")
		if strings.Count(text, "False")+unknown != 6 || len(seen)+unknown < 6 || unknown > 1 {
			t.Errorf("write %d: %d effects, and the model reads %s", k, len(seen), text)
		}
		if before == 5 && len(seen) == 6 && strings.Contains(text, "[False, False, False, False, True, False]") {
			fifth = true
		}
	}
	if !fifth {
		t.Error("no death came between the work of the fifth call and its end")
	}
}

// Calls that only read run side by side, also when the program dies among them.
func TestTogether(t *testing.T) {
	for k, died := 1, true; died; k++ {
		var bench testtools.Bench
		slow := func(_ context.Context, _ int, c tool.Call) (tool.Result, error) {
			time.Sleep(5 * time.Millisecond)
			return tool.Result{Text: string(c.Args)}, nil
		}
		look, send := bench.New("look", log.EffectRead, slow), bench.New("send", log.EffectOnce, slow)
		w := newWorld(t, program(`r = together([("look", {"n": 1}), ("look", {"n": 2}), ("none", {}), ("look", {"n": 3}), ("send", {"n": 4}), ("look", {"n": 5})])
print([x.text for x in r if x.ok or x.unknown])`), newScript(look, send)...)
		w.policy.Script = true
		died = w.live(k, k%2 == 0)
		if !died && bench.Most() < 2 {
			t.Errorf("at most %d ran at once", bench.Most())
		}
		w.live(0, false)
		text := all(w.request())
		for n := 1; n <= 5; n++ {
			if n != 4 && !strings.Contains(text, fmt.Sprintf(`{\"n\":%d}`, n)) {
				t.Errorf("write %d: result %d is missing in %s", k, n, text)
			}
		}
		if bench.Clashes() != 0 || len(send.Calls()) > 1 || len(open(w.entries())) != 0 {
			t.Errorf("write %d: %d clashes, sent %d times", k, bench.Clashes(), len(send.Calls()))
		}
	}
}

// A person stops the run while two reads are open inside a script. Both are closed.
func TestAStopAmongReadsOfAScript(t *testing.T) {
	var bench testtools.Bench
	var w *world
	var r *Run
	look := bench.New("look", log.EffectRead, func(ctx context.Context, n int, _ tool.Call) (tool.Result, error) {
		if n == 2 {
			w.signal(log.SignalStop)
			r.Look()
		}
		<-ctx.Done()
		return tool.Result{}, ctx.Err()
	})
	w = newWorld(t, program(`together([("look", {"n": 1}), ("look", {"n": 2})])`), newScript(look)...)
	w.policy.Script = true
	r = must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	if _, err := r.Go(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := w.ends(); len(open(w.entries())) != 0 || len(got) != 3 {
		t.Errorf("%d ends, and %d are open", len(got), len(open(w.entries())))
	}
}

// A question inside a script waits while no program holds the run. After the answer no call that is over runs again.
func TestAQuestionInsideAScript(t *testing.T) {
	var bench testtools.Bench
	look, send := bench.New("look", log.EffectRead, nil), bench.New("send", log.EffectOnce, nil)
	w := newWorld(t, program("look(n=1)\nr = send(n=2)\nprint('sent', r.ok)"), newScript(look, send)...)
	w.policy.Script, w.policy.Tools.Allow, w.policy.Tools.Ask = true, []string{"look"}, []string{"send"}
	w.asker = func(log.Ask, time.Time) {}
	r := must[*Run](t)(w.takeUp(w.disk.Open(0, false)))
	r.cfg.LeaveAtAsk = true
	var waits *Waits
	if _, err := r.Go(t.Context()); !errors.As(err, &waits) {
		t.Fatalf("the run did not wait: %v", err)
	}
	var ask string
	for _, e := range w.entries() {
		if a, ok := e.Body.(*log.Ask); ok {
			ask = a.Ask
		}
	}
	w.reply(ask, log.VerdictYes, "")
	w.live(0, false)
	if text := all(w.request()); look.Runs() != 1 || send.Runs() != 1 || w.kinds(log.KindAsk) != 1 || !strings.Contains(text, "sent True") {
		t.Errorf("looked %d times, sent %d times, asked %d times, %s", look.Runs(), send.Runs(), w.kinds(log.KindAsk), text)
	}
}

func TestAScriptNeedsItsKey(t *testing.T) {
	var bench testtools.Bench
	send := bench.New("send", log.EffectOnce, nil)
	w := newWorld(t, program("send()"), newScript(send)...)
	w.live(0, false)
	if send.Runs() != 0 || !strings.Contains(all(w.request()), textForbidden) {
		t.Errorf("sent %d times, %s", send.Runs(), all(w.request()))
	}
}

// The numbers in the README come from here: which of 40 files hold a word, with a script and without one.
func TestWhatAScriptSaves(t *testing.T) {
	measure := func(steps []fake.Step) (requests, size int) {
		var bench testtools.Bench
		look := bench.New("look", log.EffectRead, func(_ context.Context, n int, _ tool.Call) (tool.Result, error) {
			text := strings.Repeat("A line of a file that says nothing.\n", 100)
			if n%20 == 0 {
				text += "needle\n"
			}
			return tool.Result{Text: text}, nil
		})
		w := newWorld(t, steps, newScript(look)...)
		w.policy.Script = true
		w.live(0, false)
		if look.Runs() != 40 {
			t.Fatalf("looked %d times", look.Runs())
		}
		for _, c := range w.model.Calls() {
			requests, size = requests+1, size+len(must[[]byte](t)(json.Marshal(c.Request.Messages)))
		}
		return requests, size
	}
	var plain []fake.Step
	for i := range 40 {
		plain = append(plain, say(log.StopTools, use("a", "look", fmt.Sprintf(`{"n":%d}`, i))))
	}
	n, size := measure(append(plain, done))
	with, small := measure(program("for i, r in enumerate(together([(\"look\", {\"n\": i}) for i in range(40)])):\n  if \"needle\" in r.text: print(i)"))
	t.Logf("without: %d requests, %d characters. With: %d requests, %d characters", n, size, with, small)
	if n != 41 || with != 2 || small*100 > size {
		t.Error("the README says something else")
	}
}
