// Package tell makes the events with which other services learn that a run has ended, and that a question waits for a
// person. They hold ids and never a text of the run.
package tell

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"time"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
)

// The subjects of the events.
const (
	Ended  = "odin.sleipnir.run.ended"
	Opened = "odin.sleipnir.question.opened"
	Closed = "odin.sleipnir.question.closed"
)

// Event is one event. The same entry always gives the same one, with the same id.
type Event struct {
	Seq         uint64 // of the entry that it comes from
	Subject, ID string
	Data        map[string]string
}

// Teller makes the events of one run from its entries.
type Teller struct {
	Run, User string // User is the client for a run that belongs to one
	Kind      string // user or client
	origin    string
	nobody    bool                   // is at the screen, so a question has its answer at once and is no event
	open      map[log.CallRef]string // the questions by their calls
	calls     map[uint64]log.CallRef
}

var states = map[log.Result]string{log.ResultCompleted: "done", log.ResultFailed: "failed", log.ResultStopped: "stopped"}

// See takes the next entry of the log, from the first one on, and gives its event or nil.
func (t *Teller) See(e log.Entry) *Event {
	if t.open == nil {
		t.open, t.calls = map[log.CallRef]string{}, map[uint64]log.CallRef{}
	}
	switch body := e.Body.(type) {
	case *log.End:
		data := map[string]string{"run": t.Run, "owner": t.User, "owner_kind": t.Kind, "owner_id": t.User, "state": states[body.Result],
			"cause": body.Cause, "at": stamp(e.At)}
		if t.origin != "" {
			data["origin_id"] = t.origin
		}
		return t.event(e, Ended, data)
	case *log.Start:
		t.nobody = !body.Person
		if body.Origin != nil {
			t.origin = body.Origin.ID
		}
	case *log.Ask:
		if t.nobody {
			return nil
		}
		t.open[body.For] = body.Ask
		kind := "call"
		if body.Tool == tool.AskName {
			kind = "question"
		}
		return t.event(e, Opened, map[string]string{"question": body.Ask, "person": t.User, "run": t.Run, "kind": kind,
			"until": stamp(e.At.Add((policy.Questions{}).Timeout())), "link": "/sleipnir/v1/runs/" + t.Run + "/asks"})
	case *log.Answer:
		for ref, ask := range t.open {
			if ask != body.Ask {
				continue
			}
			how := "ended"
			switch body.By {
			case log.ByPerson:
				how = "answered"
			case log.ByTimeout:
				how = "timeout"
			}
			return t.close(e, ref, how)
		}
	case *log.ToolStart:
		t.calls[e.Seq] = body.For
	case *log.ToolEnd:
		ref := t.calls[body.Start]
		if body.For != nil {
			ref = *body.For
		}
		delete(t.calls, body.Start)
		if t.open[ref] != "" {
			return t.close(e, ref, "ended")
		}
	}
	return nil
}

func (t *Teller) close(e log.Entry, ref log.CallRef, how string) *Event {
	ask := t.open[ref]
	delete(t.open, ref)
	return t.event(e, Closed, map[string]string{"question": ask, "how": how})
}

func stamp(at time.Time) string { return at.UTC().Format(time.RFC3339) }

var crockford = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

func (t *Teller) event(e log.Entry, subject string, data map[string]string) *Event {
	sum := sha256.Sum256(binary.BigEndian.AppendUint64([]byte(t.Run), e.Seq))
	// An id of Odin has a time in front and then 80 bits.
	id := binary.BigEndian.AppendUint64(nil, uint64(e.At.UnixMilli())<<16)[:6]
	id = append(id, sum[:10]...)
	return &Event{Seq: e.Seq, Subject: subject, ID: "evt_" + ulid(id), Data: data}
}

// ulid writes 128 bits as 26 letters, with two zero bits in front.
func ulid(b []byte) string {
	// 130 bits are 26 letters. Shift the 128 bits by two to the right.
	shifted := make([]byte, 17)
	for i, v := range b {
		shifted[i] |= v >> 2
		shifted[i+1] = v << 6
	}
	return crockford.EncodeToString(shifted)[:26]
}
