package door

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

// Door is one way to ask a model.
type Door interface {
	// Call sends the request and reads the answer as it comes. Each piece goes to emit, which may be nil, and the whole
	// answer comes back at the end. After an error nothing of the pieces counts: an answer is whole or it is none.
	Call(ctx context.Context, req *Request, opt Options, emit func(Event)) (*Answer, error)
}

// Options are what a call needs beside the request. None of them changes what the model reads.
type Options struct {
	Model string
	// MaxTokens is the most that the answer may hold.
	MaxTokens int
	// Header goes with the call as it is. The headers of the door itself win over it.
	Header http.Header
	// Ceiling is the most that the whole run may cost, in credits of the gateway of Odin. With one, an answer that does not
	// say that this ceiling holds is not read, and the call gives ErrNoCeiling.
	Ceiling int64
}

// Event is a piece of an answer that is still coming. It is for people who watch, and nothing is decided on it.
type Event struct {
	// Type is BlockText or BlockThinking with the new part of the text, or BlockToolCall when a call begins.
	Type BlockType
	Text string
	Call string
	Tool string
}

// Answer is one whole answer.
type Answer struct {
	// Raw is the body as the door gave it. The log names it as a blob.
	Raw    []byte
	Blocks []log.Block
	// Stop is log.StopTools only if there is a call to run.
	Stop  log.Stop
	Usage log.Usage
	// CallID and ServedModel are the headers odin-call-id and odin-served-model. Only the gateway of Odin sends them.
	CallID      string
	ServedModel string
}

// MaxBody is the most bytes that the body of an answer may have. A provider can need some 300 bytes for one token.
const MaxBody = 64 << 20

// MaxBlocks is the most bytes that the blocks of an answer may have as JSON. They stand in one line of the log, and this
// leaves room for the rest of the entry.
const MaxBlocks = log.MaxLine - 64<<10

var (
	// ErrRequest says that a request cannot be sent. No try was made.
	ErrRequest = errors.New("door: the request cannot be sent")
	// ErrCut says that an answer ended in the middle.
	ErrCut = errors.New("door: the answer was cut off")
	// ErrAnswer says that an answer does not follow the rules of its door.
	ErrAnswer = errors.New("door: the answer cannot be read")
	// ErrTooLong says that an answer is over MaxBody or MaxBlocks.
	ErrTooLong = errors.New("door: the answer is too long")
	// ErrNoCeiling says that the gateway does not hold the run to its ceiling.
	ErrNoCeiling = errors.New("door: nothing holds the run to its ceiling")
	// ErrBound says that the provider refused thinking because something before it has changed. The same request gets
	// the same refusal. One without the older thinking does not.
	ErrBound = errors.New("door: the thinking is bound to another conversation")
)

// The codes with which the gateway of Odin says why it refused a call for its cost or its rate.
const (
	CodeCeiling     = "ceiling_reached"
	CodeRateLimited = "rate_limited"
)

// Error is a refusal of the other side.
type Error struct {
	// Status is the status of the reply. It is 200 when the error came inside an answer that had begun.
	Status int
	Type   string
	// Code and Details come from the gateway of Odin. A provider may give neither.
	Code    string
	Message string
	Details jsontext.Value
	// RetryAfter is 0 when the other side named no time.
	RetryAfter time.Duration
	CallID     string

	bound bool
}

// detail gives a text out of the details, or nothing.
func (e *Error) detail(name string) string {
	var all map[string]any
	if json.Unmarshal(e.Details, &all) != nil {
		return ""
	}
	text, _ := all[name].(string)
	return text
}

// Ceiling says whose spending limit was reached, such as run or user. It is empty if the gateway has refused for another
// reason.
func (e *Error) Ceiling() string {
	if e.Code != "ceiling_reached" {
		return ""
	}
	return cmp.Or(e.detail("subject_kind"), "unknown")
}

func (e *Error) Error() string {
	kind := e.Type
	if e.Code != "" {
		kind = e.Code
	}
	return fmt.Sprintf("door: refused with status %d, %s: %s", e.Status, kind, e.Message)
}

func (e *Error) Unwrap() error {
	if e.bound {
		return ErrBound
	}
	return nil
}

// maxMessage is how much of the text of an error is kept. The text is the other side's, so it is data.
const maxMessage = 1000

func shorten(s string) string {
	if len(s) > maxMessage {
		s = s[:maxMessage]
	}
	return strings.ToValidUTF8(s, "")
}
