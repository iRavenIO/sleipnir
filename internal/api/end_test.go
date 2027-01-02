package api

import (
	"testing"

	"github.com/iRavenIO/sleipnir/log"
)

func TestAtEnd(t *testing.T) {
	entries := func(bodies ...log.Body) (out []log.Entry) {
		for _, b := range bodies {
			out = append(out, log.Entry{Body: b})
		}
		return out
	}
	turns, done := &log.End{Sentence: "No turns are left."}, &log.End{Sentence: "The model has finished."}
	for name, c := range map[string]struct {
		in              []log.Entry
		sentence, level any
	}{
		"nothing from outside": {entries(&log.Start{}, done), done.Sentence, nil},
		"a text from outside":  {entries(&log.Start{}, &log.Mark{}, done), done.Sentence, "stranger"},
		"the last end counts":  {entries(&log.Start{}, turns, &log.User{}, done), done.Sentence, nil},
	} {
		if sentence, read := atEnd(c.in); sentence != c.sentence || read["level"] != c.level {
			t.Errorf("%s: %v, %v", name, sentence, read)
		}
	}
}
