package tell

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/ids"

	"github.com/iRavenIO/sleipnir/log"
)

func TestEvents(t *testing.T) {
	at := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	first, second, third := log.CallRef{Answer: 3}, log.CallRef{Answer: 3, Block: 1}, log.CallRef{Answer: 3, Block: 2}
	const secret = "a text of the run"
	bodies := []log.Body{
		&log.User{Text: secret},
		&log.Ask{Ask: "ask_1", For: first, Tool: "send", Touches: secret, Args: secret},
		&log.Answer{Ask: "ask_1", By: log.ByPerson, Verdict: log.VerdictYes, Words: secret},
		&log.Answer{Ask: "ask_1", By: log.ByPerson, Verdict: log.VerdictNo, Ignored: true},
		&log.ToolStart{For: first},
		&log.ToolEnd{Start: 5, Text: secret},
		&log.Ask{Ask: "ask_2", For: second, Tool: "ask", Touches: secret},
		&log.Answer{Ask: "ask_2", By: log.ByTimeout, Verdict: log.VerdictNo},
		&log.Ask{Ask: "ask_3", For: third, Tool: "send", Touches: secret},
		&log.ToolEnd{For: &third, Text: secret},
		&log.End{Result: log.ResultStopped, Cause: "person", Sentence: secret},
		&log.End{Result: log.ResultCompleted, Cause: "done"},
		&log.End{Result: log.ResultFailed, Cause: "policy"},
	}
	want := map[int]string{2: "opened call", 3: "closed answered", 7: "opened question", 8: "closed timeout", 9: "opened call", 10: "closed ended",
		11: "ended stopped", 12: "ended done", 13: "ended failed"}
	one, again, known := Teller{Run: "slr_1", Kind: "user", User: "usr_1"}, Teller{Run: "slr_1", Kind: "user", User: "usr_1"}, map[string]bool{}
	for i, body := range bodies {
		e := log.Entry{Seq: uint64(i + 1), At: at, Body: body}
		got, same := one.See(e), again.See(e)
		if got == nil {
			if want[i+1] != "" {
				t.Errorf("entry %d gives nothing", i+1)
			}
			continue
		}
		d := got.Data
		if is := got.Subject[strings.LastIndex(got.Subject, ".")+1:] + " " + d["state"] + d["how"] + d["kind"]; is != want[i+1] {
			t.Errorf("entry %d: %s", i+1, is)
		}
		if same.ID != got.ID || !maps.Equal(same.Data, d) || known[got.ID] || !ids.Valid(got.ID, "evt") {
			t.Errorf("entry %d: the ids %s and %s", i+1, got.ID, same.ID)
		}
		if made, err := ids.Time(got.ID); err != nil || !made.Equal(at) {
			t.Errorf("%v %v", made, err)
		}
		known[got.ID] = true
		for name, v := range d {
			if v == "" || strings.Contains(v, secret) {
				t.Errorf("entry %d: %s is %q", i+1, name, v)
			}
		}
	}
}

// Nobody is asked, so nobody is told.
func TestTeller_NobodyAtTheScreen(t *testing.T) {
	one := Teller{Run: "slr_1", Kind: "client", User: "kcl_1"}
	for i, body := range []log.Body{&log.Start{Origin: &log.Origin{ID: "fir_1", Schedule: "sch_1"}}, &log.Ask{Ask: "ask_1", Tool: "send"}, &log.Answer{Ask: "ask_1", By: log.ByNobody, Verdict: log.VerdictNo}} {
		if got := one.See(log.Entry{Seq: uint64(i + 1), Body: body}); got != nil {
			t.Errorf("entry %d gives %v", i+1, got)
		}
	}
	got := one.See(log.Entry{Seq: 4, Body: &log.End{Result: log.ResultStopped, Cause: "ceiling"}})
	want := map[string]string{"run": "slr_1", "owner": "kcl_1", "owner_kind": "client", "owner_id": "kcl_1", "state": "stopped", "cause": "ceiling",
		"origin_id": "fir_1", "at": "0001-01-01T00:00:00Z"}
	if got == nil || !maps.Equal(got.Data, want) {
		t.Errorf("the end gives %v", got)
	}
}
