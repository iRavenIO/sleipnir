package log

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
)

// MarshalItem writes what waits for the holder of a run: a User, an Answer, a Signal, a Model or a
// Compact that is a reset. It has the form of an entry
// without a number, {"kind":"user","body":{"text":"hello"}}. The body names no item, because the holder fills that in.
func MarshalItem(b Body) ([]byte, error) {
	if err := checkItemBody(b); err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Kind Kind `json:"kind"`
		Body Body `json:"body"`
	}{b.Kind(), b})
}

// ParseItem reads the data of an item and gives the body with the id of the item in it. It is as strict as the reader of
// a log.
func ParseItem(it Item) (Body, error) {
	var v struct {
		Kind Kind           `json:"kind"`
		Body jsontext.Value `json:"body"`
	}
	if err := json.Unmarshal(it.Data, &v, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("item %.64q: %w", it.ID, err)
	}
	b, err := newBody(v.Kind)
	if err != nil {
		return nil, fmt.Errorf("item %.64q: %w", it.ID, err)
	}
	if err := json.Unmarshal(v.Body, b, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("item %.64q: %w", it.ID, err)
	}
	if err := checkItemBody(b); err != nil {
		return nil, fmt.Errorf("item %.64q: %w", it.ID, err)
	}
	switch b := b.(type) {
	case *User:
		b.Item = it.ID
	case *Answer:
		b.Item = it.ID
	case *Signal:
		b.Item = it.ID
	case *Model:
		b.Item = it.ID
	case *Compact:
		b.Item = it.ID
		return b, checkItem(it.ID) // it has no range yet
	}
	if err := b.check(1); err != nil {
		return nil, fmt.Errorf("item %.64q: %w", it.ID, err)
	}
	return b, nil
}

func checkItemBody(b Body) error {
	var item string
	switch b := b.(type) {
	case *User:
		item = b.Item
	case *Answer:
		item = b.Item
		if b.By != ByPerson || b.Ignored {
			return errors.New("an answer that waits comes from a person, and nobody has judged it yet")
		}
	case *Signal:
		item = b.Item
	case *Model:
		item = b.Item
		if b.Ignored || b.Tokens != 0 {
			return errors.New("nobody has judged or measured a change of the model that waits")
		}
	case *Compact:
		if !b.Reset || b.From != 0 || b.To != 0 || b.Item != "" {
			return errors.New("of the compactions only a reset can wait, and it has no range and names no item")
		}
		return need("summary", b.Summary)
	default:
		return errors.New("only a message, an answer, a signal, a model or a reset can wait")
	}
	if item != "" {
		return errors.New("the body names an item")
	}
	return b.check(1)
}
