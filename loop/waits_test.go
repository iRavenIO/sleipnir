package loop

import (
	"errors"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool/testtools"
)

// The run is left at a question, also one of an inner call, and every write of it may be the last.
func TestLeavingAtAQuestion(t *testing.T) {
	for _, inner := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			var bench testtools.Bench
			send := bench.New("send", log.EffectOnce, nil)
			script := []fake.Step{letters(2), done}
			if inner {
				script = oneRecipe
			}
			w := asking(t, script, nil, send, newRecipe([2]string{"send", `{"n":1}`}, [2]string{"send", `{"n":2}`}))
			w.policy.Tools.Allow = []string{"recipe"}
			w.anew = &Anew{Person: true}
			now := testNow
			w.now = func() time.Time { return now }
			goes := func(at int) (*Waits, bool) {
				store := w.disk.Open(at, false)
				r, err := Resume(t.Context(), func() Config { c := w.config(store); c.LeaveAtAsk = true; return c }(), ResumeOptions{Anew: w.anew})
				if errors.Is(err, ErrNoRun) {
					c := w.config(store)
					c.LeaveAtAsk = true
					r, err = Start(t.Context(), c, Create{Run: w.id, Model: "small", Door: "anthropic_messages", Task: "Go.", Person: true})
				}
				if err == nil {
					_, err = r.Go(t.Context())
				}
				var waits *Waits
				if !errors.As(err, &waits) && err != nil && !store.Dead() {
					t.Fatal(err)
				}
				return waits, store.Dead()
			}
			_, died = goes(k)
			for i := range 2 {
				waits, _ := goes(0)
				if waits == nil || send.Runs() > i {
					t.Fatalf("inner %v, write %d: question %d: %+v, %d runs", inner, k, i+1, waits, send.Runs())
				}
				asks, calls := w.kinds(log.KindAsk), w.kinds(log.KindModelStart)
				now = now.Add(50 * time.Minute) // longer than the run may work in all
				if again, _ := goes(0); again == nil || again.Ask != waits.Ask || w.kinds(log.KindAsk) != asks || w.kinds(log.KindModelStart) != calls || w.kinds(log.KindEnd) != 0 {
					t.Fatalf("inner %v, write %d: then %+v", inner, k, again)
				}
				// The answer comes once the run is taken up, as the command does it.
				c := w.config(w.disk.Open(0, false))
				c.LeaveAtAsk = true
				r, err := Resume(t.Context(), c, ResumeOptions{Anew: w.anew})
				if err != nil {
					t.Fatal(err)
				}
				w.reply(waits.Ask.Ask, log.VerdictYes, "")
				var next *Waits
				if _, err := r.Go(t.Context()); err != nil && !errors.As(err, &next) {
					t.Fatal(err)
				}
				if send.Runs() != i+1 {
					t.Fatalf("inner %v, write %d: %d runs after yes %d", inner, k, send.Runs(), i+1)
				}
			}
			if end, _ := w.entries()[len(w.entries())-1].Body.(*log.End); end == nil || end.Cause != CauseDone {
				t.Errorf("inner %v, write %d: %v", inner, k, neutral(w.entries()))
			}
		}
	}
}
