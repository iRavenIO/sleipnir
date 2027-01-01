package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// The versions of the protocol that the client speaks. Since the newer one a server keeps no session.
const (
	sessionless = "2026-07-28"
	legacy      = "2025-11-25"
)

// handshakes says which versions a server may choose in the handshake of the older kind.
var handshakes = []string{legacy, "2025-06-18", "2025-03-26"}

// maxAnswer bounds what is read of one answer.
const maxAnswer = 4 << 20

// errNotSent says that no byte of a request has left.
var errNotSent = errors.New("nothing was sent")

// rpcError is the error object of a valid answer.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%.2000s (%d)", e.Message, e.Code) }

// client speaks to one server over HTTP. It sends each request once: no retry, no redirect and no second connection for
// a stream that was cut.
type client struct {
	url  string
	http *http.Client
	ids  atomic.Int64

	mu      sync.Mutex // held during the handshake
	version string     // empty before the handshake, and again once the server has forgotten it
	session string
}

// connect finds the version that the server speaks, unless it is known.
func (c *client) connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != "" {
		return nil
	}
	var found struct {
		Versions []string `json:"supportedVersions"`
	}
	err := c.ask(ctx, state{version: sessionless}, "server/discover", "", map[string]any{}, nil, &found)
	if err == nil {
		for _, v := range found.Versions {
			if v == sessionless {
				c.version = sessionless
				return nil
			}
		}
	}
	if errors.Is(err, errNotSent) || ctx.Err() != nil {
		return err
	}
	// Any other answer is that of a server that does not know this question.
	var begun struct {
		Version string `json:"protocolVersion"`
	}
	var session string
	hello := map[string]any{"protocolVersion": legacy, "capabilities": struct{}{}, "clientInfo": self}
	if err := c.ask(ctx, state{}, "initialize", "", hello, func(h http.Header) { session = h.Get("Mcp-Session-Id") }, &begun); err != nil {
		return fmt.Errorf("the handshake: %w", err)
	}
	known := false
	for _, v := range handshakes {
		known = known || v == begun.Version
	}
	if !known {
		return fmt.Errorf("the handshake: the server speaks the version %.40q", begun.Version)
	}
	s := state{begun.Version, session}
	if err := c.ask(ctx, s, "notifications/initialized", "", map[string]any{}, nil, nil); err != nil {
		return fmt.Errorf("the handshake: %w", err)
	}
	c.version, c.session = s.version, s.session
	return nil
}

// state is what the handshake came to.
type state struct{ version, session string }

func (c *client) state() state {
	c.mu.Lock()
	defer c.mu.Unlock()
	return state{c.version, c.session}
}

// forget makes the next request begin with a new handshake.
func (c *client) forget(s state) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s == (state{c.version, c.session}) {
		c.version, c.session = "", ""
	}
}

var self = map[string]string{"name": "sleipnir", "version": "1"}

// ask sends one request and reads its answer into result. Without result it is a notification, which has no answer. The
// error is a *rpcError only for an answer that is valid and came with a status of success. It is errNotSent if nothing
// has left. After any other error nobody knows what the server did.
func (c *client) ask(ctx context.Context, s state, method, name string, params map[string]any, header func(http.Header), result any, extra ...[2]string) error {
	if s.version == sessionless {
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    s.version,
			"io.modelcontextprotocol/clientInfo":         self,
			"io.modelcontextprotocol/clientCapabilities": struct{}{},
		}
	}
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	id := strconv.FormatInt(c.ids.Add(1), 10)
	if result != nil {
		message["id"] = jsontext.Value(id)
	}
	body, err := json.Marshal(message, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("%w: %w", errNotSent, err)
	}
	var sent atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Store(true) }})
	req, err := http.NewRequestWithContext(traced, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %w", errNotSent, err)
	}
	// Each request has a connection of its own. On one that was used before, the transport may send a request again.
	req.Close, req.GetBody = true, nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "sleipnir")
	if s.version != "" {
		req.Header.Set("MCP-Protocol-Version", s.version)
	}
	if s.session != "" {
		req.Header.Set("Mcp-Session-Id", s.session)
	}
	if s.version == sessionless {
		req.Header.Set("Mcp-Method", method)
		if name != "" {
			req.Header.Set("Mcp-Name", headerValue(name))
		}
		for _, h := range extra {
			req.Header.Set("Mcp-Param-"+h[0], headerValue(h[1]))
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if at := (*url.Error)(nil); errors.As(err, &at) {
			err = at.Err // it names the whole address, and some hold a key
		}
		if !sent.Load() {
			return fmt.Errorf("%w: %w", errNotSent, err)
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the status is %d", resp.StatusCode)
	}
	if header != nil {
		header(resp.Header)
	}
	if result == nil {
		return nil
	}
	return read(resp, id, result)
}

// read finds the answer to a request in a body, which is either the answer alone or a stream of events.
func read(resp *http.Response, id string, result any) error {
	limited := &io.LimitedReader{R: resp.Body, N: maxAnswer + 1}
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch kind {
	case "application/json":
		data, err := io.ReadAll(limited)
		if err != nil {
			return err
		}
		if len(data) > maxAnswer {
			return errTooLong
		}
		mine, err := take(data, id, result)
		if !mine && err == nil {
			err = errors.New("the answer belongs to another request")
		}
		return err
	case "text/event-stream":
		lines := bufio.NewScanner(limited)
		lines.Buffer(make([]byte, 0, 64<<10), maxAnswer)
		var data []byte
		for lines.Scan() {
			line := lines.Bytes()
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(append(data, bytes.TrimPrefix(value, []byte(" "))...), '\n')
			}
			if len(line) > 0 || len(data) == 0 {
				continue
			}
			if mine, err := take(data, id, result); mine || err != nil {
				return err
			}
			data = data[:0]
		}
		if limited.N <= 0 {
			return errTooLong
		}
		if err := lines.Err(); err != nil {
			return err
		}
		return errors.New("the stream ended before the answer")
	}
	return fmt.Errorf("an answer of the type %.80q", resp.Header.Get("Content-Type"))
}

var errTooLong = fmt.Errorf("the answer has more than %d bytes", maxAnswer)

// take reads a message. mine is false for one that does not answer the request, such as a notification.
func take(data []byte, id string, result any) (mine bool, err error) {
	var m struct {
		Version string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Method  string         `json:"method"`
		Result  jsontext.Value `json:"result"`
		Error   *rpcError      `json:"error"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return false, err
	}
	// A server that could not read the id of a request answers with null.
	if m.Method != "" || string(m.ID) != id && (m.Error == nil || len(m.ID) > 0 && m.ID.Kind() != 'n') {
		return false, nil
	}
	switch {
	case m.Version != "2.0" || (m.Error == nil) == (m.Result == nil):
		return true, errors.New("the answer is none of the protocol")
	case m.Error != nil:
		return true, m.Error
	}
	return true, json.Unmarshal(m.Result, result)
}

// headerValue gives a text in the form that the protocol has for headers.
func headerValue(s string) string {
	plain := s == strings.TrimSpace(s) && !strings.HasPrefix(s, "=?base64?")
	for _, r := range s {
		plain = plain && r >= ' ' && r <= '~'
	}
	if plain {
		return s
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}
