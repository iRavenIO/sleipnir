package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"unicode/utf8"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/tool/form"
)

// maxFacts is how many characters the facts may have.
const maxFacts = 40_000

func (s *settings) readForm(formFile, factsFile string) (err error) {
	if formFile != "" {
		if s.form, err = os.ReadFile(formFile); err != nil {
			return err
		}
		if _, err := form.Read(s.form); err != nil {
			return fmt.Errorf("--form: %w", err)
		}
	}
	if factsFile != "" {
		if s.facts, err = os.ReadFile(factsFile); err != nil {
			return err
		}
		if !jsontext.Value(s.facts).IsValid() || utf8.RuneCount(s.facts) > maxFacts {
			return fmt.Errorf("--facts names a file with JSON of at most %d characters", maxFacts)
		}
	}
	return nil
}

// fitsForm refuses another form than the one that the run began with. Without the flags the run keeps what it has.
func (s *settings) fitsForm(start *log.Start) error {
	for _, f := range []struct {
		name string
		text []byte
		had  string
	}{{"form", s.form, start.Form}, {"facts", s.facts, start.Facts}} {
		if sum := sha256.Sum256(f.text); f.text != nil && hex.EncodeToString(sum[:]) != f.had {
			return wrong{fmt.Errorf("this run has begun with another --%s, or with none", f.name)}
		}
	}
	return nil
}

// handedIn gives what a run has handed in, or nil. A form is compared once more with its schema before anybody reads it.
func handedIn(ctx context.Context, store log.Store, entries []log.Entry, end *log.End) (jsontext.Value, error) {
	if end == nil || end.Value == "" {
		return nil, nil
	}
	value, err := store.GetBlob(ctx, end.Value, 0, -1)
	if err != nil || end.Outcome != log.OutcomeForm {
		return value, err
	}
	start, ok := entries[0].Body.(*log.Start)
	if !ok {
		return nil, loop.ErrLog
	}
	text, err := store.GetBlob(ctx, start.Form, 0, -1)
	if err != nil {
		return nil, err
	}
	schema, err := form.Read(text)
	if err != nil {
		return nil, err
	}
	if schema.Wrong(string(value)) != "" {
		return nil, errors.New("what the run has handed in does not fit its form")
	}
	return value, nil
}
