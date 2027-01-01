package door

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

// This file holds what the doors share: the call over HTTP, the refusals, and the rules for a request and an answer.

// caller sends the bodies of one door.
type caller struct {
	url string
	// sign is a function and no field with the key, so that no print of a door shows the key.
	sign func(http.Header)
}

func newCaller(base, path string, sign func(http.Header)) caller {
	return caller{url: strings.TrimRight(base, "/") + path, sign: sign}
}

// reader puts an answer together from the data of its events.
type reader interface {
	// event says whether the answer is at its end.
	event(data []byte) (done bool, err error)
	finish() (*Answer, error)
}

func (c *caller) post(ctx context.Context, body []byte, opt Options, r reader) (*Answer, error) {
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRequest, err)
	}
	for name, values := range opt.Header {
		for _, v := range values {
			hr.Header.Add(name, v)
		}
	}
	hr.Header.Set("content-type", "application/json")
	hr.Header.Set("accept", "text/event-stream")
	ceiling := strconv.FormatInt(opt.Ceiling, 10)
	if opt.Ceiling > 0 {
		hr.Header.Set("odin-run-ceiling", ceiling)
	}
	c.sign(hr.Header)

	res, err := client.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("door: %w", err)
	}
	defer res.Body.Close()
	callID := shorten(res.Header.Get("odin-call-id"))
	if opt.Ceiling > 0 && res.StatusCode/100 == 2 && res.Header.Get("odin-run-ceiling-in-force") != ceiling {
		return nil, ErrNoCeiling
	}
	if res.StatusCode != http.StatusOK {
		refused := refusal(res, callID)
		if opt.Ceiling > 0 && refused.Status == http.StatusForbidden && refused.detail("permission") == "huginn.ceiling.run" {
			return nil, ErrNoCeiling
		}
		return nil, refused
	}
	if kind, _, _ := mime.ParseMediaType(res.Header.Get("content-type")); kind != "text/event-stream" {
		return nil, fmt.Errorf("%w: it is %.64q and no stream", ErrAnswer, kind)
	}

	var raw bytes.Buffer
	if err := readEvents(res.Body, &raw, r.event); err != nil {
		var refused *Error
		if errors.As(err, &refused) {
			refused.Status, refused.CallID = res.StatusCode, callID
		}
		return nil, err
	}
	answer, err := r.finish()
	if err != nil {
		return nil, err
	}
	blocks, err := json.Marshal(answer.Blocks)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	if len(blocks) > MaxBlocks {
		return nil, ErrTooLong
	}
	answer.Raw = raw.Bytes()
	answer.CallID, answer.ServedModel = callID, shorten(res.Header.Get("odin-served-model"))
	return answer, nil
}

// wireError is an error in the form that all doors share.
type wireError struct {
	Type    string         `json:"type"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details jsontext.Value `json:"details"`
}

func (e wireError) refusal() *Error {
	return &Error{Type: shorten(e.Type), Code: shorten(e.Code), Message: shorten(e.Message), Details: e.Details.Clone()}
}

// boundSentence is all that tells a request with bound thinking from any other bad request.
const boundSentence = "The block is bound to a different conversation"

func refusal(res *http.Response, callID string) *Error {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10)) // a part of the text is still worth a report
	var v struct {
		Error wireError `json:"error"`
	}
	if json.Unmarshal(body, &v) != nil {
		v.Error = wireError{Type: "unknown", Message: string(body)}
	}
	e := v.Error.refusal()
	e.Status, e.CallID = res.StatusCode, callID
	e.RetryAfter = retryAfter(res.Header.Get("retry-after"), time.Now())
	e.bound = res.StatusCode == http.StatusBadRequest && strings.Contains(v.Error.Message, boundSentence)
	return e
}

// retryAfter reads both forms of the header Retry-After: seconds and a date.
func retryAfter(s string, now time.Time) time.Duration {
	if n, err := strconv.ParseUint(s, 10, 31); err == nil {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// sendable refuses what no door can send.
func sendable(req *Request, opt Options) error {
	switch {
	case req.Open > 0:
		return fmt.Errorf("%w: %d tool calls have no result", ErrRequest, req.Open)
	case len(req.Messages) == 0:
		return fmt.Errorf("%w: it has no message", ErrRequest)
	case opt.Model == "" || opt.MaxTokens < 1:
		return fmt.Errorf("%w: the model or the most tokens are not set", ErrRequest)
	}
	return nil
}

func unknownBlock(message int, b Block) error {
	return fmt.Errorf("%w: message %d holds a block of the type %.64q, which does not belong there", ErrRequest, message, string(b.Type))
}

// isObject says whether the arguments of a call are what every provider wants back: a JSON object. A model can write
// arguments that are none, for example when its answer was cut off. The log keeps those, and a request says {}.
func isObject(args string) bool {
	v := jsontext.Value(args)
	return v.IsValid() && v.Kind() == '{'
}

func object(args string) string {
	if isObject(args) {
		return args
	}
	return "{}"
}

// settle gives the neutral cause of the end. A cause that this program does not know is invalid, so that no call runs on
// a guess. So is an answer whose calls and cause contradict each other: calls run only when the cause says so.
func settle(stop log.Stop, known bool, blocks []log.Block) log.Stop {
	calls := slices.ContainsFunc(blocks, func(b log.Block) bool { return b.Type == log.BlockToolCall })
	if !known || (stop == log.StopTools && !calls) || (stop == log.StopDone && calls) {
		return log.StopInvalid
	}
	return stop
}

func eventType(data []byte) (string, error) {
	var v struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return "", fmt.Errorf("%w: %w", ErrAnswer, err)
	}
	return v.Type, nil
}

func tell(emit func(Event), e Event) {
	if emit != nil && (e.Text != "" || e.Type == BlockToolCall) {
		emit(e)
	}
}
