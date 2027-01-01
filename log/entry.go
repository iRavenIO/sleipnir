// Package log keeps the state of a run: one append-only log of entries, the blobs that they name and the inbox.
// Everything else about a run is derived from its log.
package log

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
)

// Version is the version of the entry form that this package reads and writes.
const Version = 1

// MaxLine is the size in bytes that the line of an entry may have, without its newline.
const MaxLine = 16 << 20

// timeForm is RFC 3339 in UTC with milliseconds, the only form that an entry may have.
const timeForm = "2006-01-02T15:04:05.000Z"

// Entry is one entry of a log. A caller makes one with NewEntry; the store gives it its number and its place in the
// chain.
type Entry struct {
	Seq uint64
	// Prev is the SHA-256 of the line before, without its newline. The first entry has none.
	Prev string
	At   time.Time
	Body Body
}

// NewEntry makes an entry that a store can append. The time is kept in UTC and in whole milliseconds.
func NewEntry(at time.Time, body Body) Entry {
	return Entry{At: at.UTC().Truncate(time.Millisecond), Body: body}
}

// line is the form of an entry in the log.
type line struct {
	V    int            `json:"v"`
	Seq  uint64         `json:"seq"`
	Prev string         `json:"prev"`
	At   string         `json:"at"`
	Kind Kind           `json:"kind"`
	Body jsontext.Value `json:"body"`
}

// Chain checks and makes the lines of one log in their order. Its zero value stands before the first line.
type Chain struct {
	last  uint64
	prev  string
	outer *outerCalls // never changed, so a copy of a chain goes on by itself
	_     [0]func()   // two chains are compared with Same and not with ==
}

// Same says whether two chains have read the same lines. The last of them names all the others.
func (c *Chain) Same(other *Chain) bool { return c.last == other.last && c.prev == other.prev }

// Next is the number of the entry that comes next.
func (c *Chain) Next() uint64 { return c.last + 1 }

// Read takes the next line of the log, without its newline. A line that it refuses does not move the chain.
func (c *Chain) Read(data []byte) (Entry, error) {
	e, err := parse(data)
	if err != nil {
		return Entry{}, err
	}
	if e.Seq != c.Next() {
		return Entry{}, fmt.Errorf("seq is %d and not %d", e.Seq, c.Next())
	}
	if e.Prev != c.prev {
		return Entry{}, errors.New("prev is not the SHA-256 of the line before")
	}
	if (e.Seq == 1) != (e.Body.Kind() == KindStart) {
		return Entry{}, errors.New("a log begins with start, and start stands nowhere else")
	}
	if err := e.Body.check(e.Seq); err != nil {
		return Entry{}, fmt.Errorf("%s: %w", e.Body.Kind(), err)
	}
	if err := c.follow(e); err != nil {
		return Entry{}, fmt.Errorf("%s: %w", e.Body.Kind(), err)
	}
	sum := sha256.Sum256(data)
	c.last, c.prev = e.Seq, hex.EncodeToString(sum[:])
	return e, nil
}

// Line makes the next line of the log, without its newline, and gives the entry as a reader will see it. What Read
// would refuse is refused here, so it is never written. The chain does not move until Read takes the line.
func (c *Chain) Line(e Entry) ([]byte, Entry, error) {
	if e.Seq != 0 || e.Prev != "" {
		return nil, Entry{}, errors.New("this entry already has a place in a log")
	}
	if e.Body == nil || e.At.IsZero() {
		return nil, Entry{}, errors.New("this entry has no body or no time")
	}
	e.Seq, e.Prev = c.Next(), c.prev
	data, err := MarshalEntry(e)
	if err != nil {
		return nil, Entry{}, err
	}
	after := *c
	read, err := after.Read(data)
	return data, read, err
}

// MarshalEntry writes an entry as its line in the log, without the newline.
func MarshalEntry(e Entry) ([]byte, error) {
	body, err := json.Marshal(e.Body)
	if err != nil {
		return nil, err
	}
	return json.Marshal(line{Version, e.Seq, e.Prev, e.At.UTC().Format(timeForm), e.Body.Kind(), body})
}

// parse reads one line. Members are matched by their exact names; an unknown one and one that comes twice are refused
// by the decoder. What the decoder lets pass, such as a member that is missing or null, is found by writing the entry
// again: it must be the same JSON value as the line.
func parse(data []byte) (Entry, error) {
	if len(data) > MaxLine {
		return Entry{}, fmt.Errorf("the line is longer than %d bytes", MaxLine)
	}
	if len(data) == 0 || data[0] != '{' || data[len(data)-1] != '}' {
		return Entry{}, errors.New("the line is not one JSON object")
	}
	var l line
	if err := json.Unmarshal(data, &l, json.RejectUnknownMembers(true)); err != nil {
		return Entry{}, err
	}
	if l.V != Version {
		return Entry{}, fmt.Errorf("unknown version %d", l.V)
	}
	body, err := newBody(l.Kind)
	if err != nil {
		return Entry{}, err
	}
	if len(l.Body) == 0 || l.Body[0] != '{' {
		return Entry{}, errors.New("body is not an object")
	}
	if err := json.Unmarshal(l.Body, body, json.RejectUnknownMembers(true)); err != nil {
		return Entry{}, fmt.Errorf("%s: %w", l.Kind, err)
	}
	at, err := time.Parse(timeForm, l.At)
	if err != nil {
		return Entry{}, errors.New("at is not a time in UTC with milliseconds")
	}
	e := Entry{Seq: l.Seq, Prev: l.Prev, At: at, Body: body}
	again, err := MarshalEntry(e)
	if err != nil {
		return Entry{}, err
	}
	same, err := sameValue(data, again)
	if err != nil {
		return Entry{}, err
	}
	if !same {
		return Entry{}, fmt.Errorf("%s: a member is missing, or has a value in another form", l.Kind)
	}
	return e, nil
}

func sameValue(a, b []byte) (bool, error) {
	va, vb := jsontext.Value(bytes.Clone(a)), jsontext.Value(bytes.Clone(b))
	if err := first(va.Canonicalize(), vb.Canonicalize()); err != nil {
		return false, err
	}
	return bytes.Equal(va, vb), nil
}
