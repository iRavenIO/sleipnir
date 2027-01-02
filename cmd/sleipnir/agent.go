package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool/form"
)

// With --input agent another program hands over one piece of work: one JSON document comes in, and one goes out. That is the
// contract for an agent of Skein, for a program on the same machine.

// maxWork is how many bytes the document may have.
const maxWork = 4 << 20

// readWork reads what is asked for. A member that this command does nothing with is refused: the caller would believe
// that it holds.
func (s *settings) readWork(in io.Reader) error {
	if in == nil {
		return errors.New("--input agent needs a document on the input")
	}
	data, err := io.ReadAll(io.LimitReader(in, maxWork+1))
	if err != nil {
		return err
	}
	if len(data) > maxWork {
		return fmt.Errorf("the document on the input has more than %d bytes", maxWork)
	}
	var work struct {
		ID      string         `json:"id"` // the name of the work at the caller; each start of the command is a new run
		Task    string         `json:"task"`
		Form    jsontext.Value `json:"form"`
		Tools   jsontext.Value `json:"tools"`
		Profile jsontext.Value `json:"profile"`
		Ceiling jsontext.Value `json:"ceiling"`
		Place   jsontext.Value `json:"place"`
	}
	if err := json.Unmarshal(data, &work, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("the document on the input: %w", err)
	}
	for _, member := range []struct {
		name  string
		value jsontext.Value
	}{{"tools", work.Tools}, {"profile", work.Profile}, {"ceiling", work.Ceiling}, {"place", work.Place}} {
		if given(member.value) {
			return fmt.Errorf("this command does nothing with the member %s of the input", member.name)
		}
	}
	if given(work.Form) {
		if _, err := form.Read(work.Form); err != nil {
			return fmt.Errorf("the form on the input: %w", err)
		}
		s.form = work.Form
	}
	s.task = work.Task
	return nil
}

func given(v jsontext.Value) bool { return len(v) > 0 && v.Kind() != 'n' }

type failure struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type read struct {
	Level string `json:"level"`
}

// handOver writes the one document that goes out. Its caller reads the end of the run there, so the exit code says only that
// the document was written.
func (s *show) handOver(entries []log.Entry, end *log.End, text string, value jsontext.Value, cause, sentence string) int {
	var out struct {
		Outcome string   `json:"outcome,omitzero"`
		Result  any      `json:"result,omitzero"`
		Read    *read    `json:"read,omitzero"`
		Failure *failure `json:"failure,omitzero"`
	}
	for _, e := range entries {
		if e.Body.Kind() == log.KindMark {
			out.Read = &read{"stranger"}
		}
	}
	switch {
	case end == nil || end.Result != log.ResultCompleted:
		out.Failure = &failure{cause, sentence}
	case end.Outcome != "":
		out.Outcome, out.Result = end.Outcome, value
	default:
		out.Result = text
	}
	s.line(out)
	return exitDone
}
