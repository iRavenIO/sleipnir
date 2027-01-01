package loop

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

const note = "Only the tests are left."

func (w *world) reset(text string) {
	w.t.Helper()
	data, err := log.MarshalItem(&log.Compact{Summary: text, Reset: true})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.disk.Open(0, false).PutItem(w.t.Context(), log.NewItemID(), data); err != nil {
		w.t.Fatal(err)
	}
}

func TestACrashAtEachWriteOfAReset(t *testing.T) {
	for _, kept := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			var bench testtools.Bench
			send := bench.New("send", log.EffectOnce, nil)
			w := newWorld(t, []fake.Step{letters(1), say(log.StopDone, text("Old words.")), say(log.StopDone, text("New words."))}, send)
			w.run(CauseDone)
			w.reset(note)
			died = w.live(k, kept)
			w.live(0, false)
			if n := w.kinds(log.KindCompact); n != 1 {
				t.Fatalf("write %d: %d resets", k, n)
			}
			// The scripted model finds its place in the request, so it begins anew too.
			got := ""
			for _, c := range w.model.Calls() {
				if got = all(&c.Request); strings.Contains(got, note) {
					break
				}
			}
			if !strings.Contains(got, note) || strings.Contains(got, "Go.") || strings.Contains(got, "Old words.") || strings.Contains(got, `{"n":1}`) {
				t.Fatalf("write %d: the request is %s", k, got)
			}
			if send.Runs() > 2 {
				t.Errorf("write %d: sent %d times", k, send.Runs())
			}
		}
	}
}

func TestWhatAResetKeeps(t *testing.T) {
	bodies := []log.Body{
		&log.User{Text: "The old task."}, answer(log.StopTools, use("a", "send", `{"n":1}`), use("b", "send", `{"n":2}`), use("c", "write", `{"path":"old/file"}`)), // 3
		&log.ToolStart{For: log.CallRef{Answer: 3}, Tool: "send", Call: "a", Effect: log.EffectOnce, ArgsSHA256: digest([]byte(`{"n":1}`))},
		&log.ToolEnd{Start: 4, Outcome: log.OutcomeUnknown, Text: "unknown one"},
		&log.ToolEnd{For: &log.CallRef{Answer: 3, Block: 1}, Outcome: log.OutcomeDenied, Text: "denied one"},
		&log.ToolStart{For: log.CallRef{Answer: 3, Block: 2}, Tool: "write", Call: "c", Effect: log.EffectRepeat, ArgsSHA256: digest(nil), After: digest(nil)},
		&log.ToolEnd{Start: 7, Outcome: log.OutcomeOK, Text: "old result"},
		&log.Mark{Entry: 8, Cause: "fetch"},
	}
	blobs := blobMap{}
	start := testStart(t, blobs, "openai_chat")
	bodies = append([]log.Body{start}, bodies...)
	bodies = append(bodies, &log.Compact{From: 2, To: uint64(len(bodies)), Summary: note, Reset: true})
	guards := func(got string) {
		t.Helper()
		for _, want := range []string{note, "unknown one", "denied one", keptMark} {
			if !strings.Contains(got, want) {
				t.Errorf("no %q in %s", want, got)
			}
		}
		for _, old := range []string{"The old task.", "old result", "old/file"} {
			if strings.Contains(got, old) {
				t.Errorf("%q is in %s", old, got)
			}
		}
	}
	req, _ := build(t, readLog(t, makeLog(t, bodies)), blobs)
	guards(all(req))

	// A summary that comes later has the note for its task.
	bodies = append(bodies, answer(log.StopDone, text("Begun.")), &log.User{Text: "A later message."}, answer(log.StopDone, text("Done.")))
	bodies = append(bodies, &log.Compact{From: 2, To: uint64(len(bodies)), Summary: "The summary."})
	req, _ = build(t, readLog(t, makeLog(t, bodies)), blobs)
	got := all(req)
	guards(got)
	if !strings.Contains(got, fmt.Sprintf("## Task\nEntry 10:\n%s", note)) || !strings.Contains(got, "A later message.") {
		t.Errorf("the task is not the note: %s", got)
	}
}

func TestAResetWhileAQuestionIsOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bench testtools.Bench
		send := bench.New("send", log.EffectOnce, nil)
		var r *Run
		w := asking(t, []fake.Step{letters(2), done}, func(w *world, n int, ask log.Ask) {
			if n > 1 {
				w.reply(ask.Ask, log.VerdictNo, "")
				return
			}
			w.reset(note)
			r.Look()
		}, send)
		w.now = time.Now
		r = w.create(log.Limits{ModelCalls: 3})
		if _, err := r.Go(t.Context()); err != nil {
			t.Fatal(err)
		}
		if send.Runs() != 0 || w.kinds(log.KindAsk) != 4 || w.kinds(log.KindCompact) != 1 {
			t.Errorf("%d runs, %v", send.Runs(), neutral(w.entries()))
		}
		for _, a := range w.answers() {
			if a.Verdict != log.VerdictNo {
				t.Errorf("answer %+v", a)
			}
		}
		// The limits are those of the whole run.
		w.reset("Once more.")
		w.run(CauseModelCalls)
	})
}
