// Package standin is an MCP server for tests. It checks what a client sends as a strict server does.
package standin

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Tool is a tool of the server. Its answer names the tool and how often it has run.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      jsontext.Value `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitzero"`
}

// Server is an MCP server. Set the members before the first request, or with Change.
type Server struct {
	// Legacy makes it a server of the older kind, with a handshake and sessions.
	Legacy bool
	// Stream makes it answer with a stream of events, and a notification in front of each answer.
	Stream bool
	Tools  []Tool
	// PerPage is how many tools stand on one page of the list. 0 is all.
	PerPage int
	// First is what happens to the answer of the first call of each tool, after the tool has run.
	First func(w http.ResponseWriter)
	// Answer gives the answer to a call in place of the usual one: a member "result" or "error".
	Answer func(name string, args jsontext.Value) string

	mu       sync.Mutex
	ran      map[string]int
	sessions int
	methods  []string
	last     http.Header
	wrong    []string
}

// Change changes the server between two requests.
func (s *Server) Change(do func(s *Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	do(s)
}

// Ran says how often a tool has run.
func (s *Server) Ran(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ran[name]
}

// Methods gives the methods of all requests in their order.
func (s *Server) Methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.methods)
}

// Header gives the header of the last request.
func (s *Server) Header() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// Wrong gives what a client did that the protocol does not allow.
func (s *Server) Wrong() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.wrong)
}

// EndSessions makes the server forget every session, as after a start anew.
func (s *Server) EndSessions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions++
}

// Cut closes the connection without an answer.
func Cut(http.ResponseWriter) { panic(http.ErrAbortHandler) }

// BadGateway answers as a proxy does that has lost the server.
func BadGateway(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }

// ServeHTTP answers one message.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	refuse := func(status int, format string, args ...any) {
		s.wrong = append(s.wrong, fmt.Sprintf(format, args...))
		w.WriteHeader(status)
	}
	var m struct {
		Version string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Method  string         `json:"method"`
		Params  struct {
			Meta struct {
				Version      string         `json:"io.modelcontextprotocol/protocolVersion"`
				Capabilities jsontext.Value `json:"io.modelcontextprotocol/clientCapabilities"`
			} `json:"_meta"`
			Cursor    string         `json:"cursor"`
			Name      string         `json:"name"`
			Arguments jsontext.Value `json:"arguments"`
		} `json:"params"`
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || json.Unmarshal(body, &m) != nil || m.Version != "2.0" || r.Method != http.MethodPost {
		refuse(http.StatusBadRequest, "no message: %s", body)
		return
	}
	accept := r.Header.Get("Accept")
	if !strings.Contains(accept, "application/json") || !strings.Contains(accept, "text/event-stream") {
		refuse(http.StatusNotAcceptable, "it accepts %q", accept)
		return
	}
	s.methods, s.last = append(s.methods, m.Method), r.Header.Clone()
	version := r.Header.Get("MCP-Protocol-Version")
	session := "s" + strconv.Itoa(s.sessions)
	switch {
	case s.Legacy && m.Method == "server/discover":
		w.WriteHeader(http.StatusBadRequest)
		return
	case s.Legacy && m.Method == "initialize":
		w.Header().Set("Mcp-Session-Id", session)
		s.answer(w, m.ID, `"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"standin","version":"1"}}`)
		return
	case s.Legacy && (r.Header.Get("Mcp-Session-Id") != session):
		w.WriteHeader(http.StatusNotFound)
		return
	case s.Legacy && version != "2025-06-18":
		refuse(http.StatusBadRequest, "%s with the version %q", m.Method, version)
		return
	case s.Legacy && m.Method == "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	case !s.Legacy && (version != "2026-07-28" || m.Params.Meta.Version != version || m.Params.Meta.Capabilities.Kind() != '{' || r.Header.Get("Mcp-Method") != m.Method || r.Header.Get("Mcp-Name") != m.Params.Name):
		refuse(http.StatusBadRequest, "%s: the header %v does not fit %s", m.Method, r.Header, body)
		return
	case m.Method == "server/discover":
		s.answer(w, m.ID, `"result":{"resultType":"complete","supportedVersions":["2026-07-28","2025-11-25"],"capabilities":{"tools":{}}}`)
		return
	case m.Method == "tools/list":
		from, _ := strconv.Atoi(m.Params.Cursor)
		to := len(s.Tools)
		if s.PerPage > 0 {
			to = min(to, from+s.PerPage)
		}
		page := struct {
			Tools []Tool `json:"tools"`
			Next  string `json:"nextCursor,omitzero"`
		}{Tools: s.Tools[from:to]}
		if to < len(s.Tools) {
			page.Next = strconv.Itoa(to)
		}
		data, err := json.Marshal(page)
		if err != nil {
			panic(err)
		}
		s.answer(w, m.ID, `"result":`+string(data))
		return
	case m.Method != "tools/call":
		refuse(http.StatusNotFound, "the method %q", m.Method)
		return
	}
	if !slices.ContainsFunc(s.Tools, func(t Tool) bool { return t.Name == m.Params.Name }) {
		s.answer(w, m.ID, `"error":{"code":-32602,"message":"There is no such tool."}`)
		return
	}
	if s.ran == nil {
		s.ran = map[string]int{}
	}
	s.ran[m.Params.Name]++
	if s.ran[m.Params.Name] == 1 && s.First != nil {
		s.First(w)
		return
	}
	if s.Answer != nil {
		s.answer(w, m.ID, s.Answer(m.Params.Name, m.Params.Arguments))
		return
	}
	s.answer(w, m.ID, fmt.Sprintf(`"result":{"content":[{"type":"text","text":"%s ran %d times"}],"isError":false}`, m.Params.Name, s.ran[m.Params.Name]))
}

func (s *Server) answer(w http.ResponseWriter, id jsontext.Value, member string) {
	text := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,%s}`, id, member)
	if !s.Stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, text)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	_, _ = io.WriteString(w, ": hello\r\n\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\r\n\r\nid: 1\r\ndata: "+text+"\r\n\r\n")
}
