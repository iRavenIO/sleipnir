// Package mcp gives a run the tools of servers that speak the Model Context Protocol over HTTP.
//
// A server may be hostile, so nothing that it says about itself decides anything. The class of a tool comes from the
// policy. The definitions are those that the server gave when the run began. Every result marks the run.
package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

// Prefix begins the name of every tool of a server: mcp__<server>__<tool>.
const Prefix = "mcp__"

const (
	// MaxOffered is how many definitions stand in the list that the model reads. If there are more, it gets two tools in
	// their place, one that finds definitions and one that calls by name.
	MaxOffered = 40

	maxDescription = 2 << 10
	maxSchema      = 64 << 10
	maxTools       = 1000
	maxPages       = 100
	openTime       = 30 * time.Second
	callTime       = 5 * time.Minute
)

// Server is a server that the caller names.
type Server struct {
	Name string // letters, digits and hyphens
	URL  string
}

var (
	serverName = regexp.MustCompile(`^[a-zA-Z0-9-]{1,32}$`)
	fullName   = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	token      = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)
)

// Check says what is wrong with the name or the address of a server.
func (s Server) Check() error {
	if !serverName.MatchString(s.Name) {
		return fmt.Errorf("%.80q is no name of a server. It has 1 to 32 letters, digits and hyphens", s.Name)
	}
	if u, err := url.Parse(s.URL); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("the address of the server %s is one such as https://example.org/mcp, without a key in it", s.Name)
	}
	return nil
}

// Options say how the tools are made.
type Options struct {
	// Client makes the connections. It must check the addresses, as that of dial.Dialer does.
	Client *http.Client
	// Reads says by its whole name whether a tool changes nothing. Every other tool is of the class once.
	Reads func(name string) bool
	// Report hears of each tool that is left out, and why.
	Report func(text string)
}

// Tool is one tool of a server.
type Tool struct {
	definition door.Tool
	server     Server
	own        string // its name at the server
	client     *client
	effect     log.Effect
	hidden     bool
}

// Open asks each server for its tools, for a run that begins. The loop keeps the definitions in the log.
func Open(ctx context.Context, servers []Server, opt Options) ([]tool.Tool, error) {
	var all []*Tool
	for i, s := range servers {
		if err := s.Check(); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(servers[:i], func(other Server) bool { return other.Name == s.Name }) {
			return nil, fmt.Errorf("two servers have the name %s", s.Name)
		}
		limited, cancel := context.WithTimeout(ctx, openTime)
		got, err := list(limited, s, opt)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("the MCP server %s: %w", s.Name, err)
		}
		all = append(all, got...)
	}
	return offer(all, len(all) > MaxOffered), nil
}

// Blobs gives the definitions that the log names.
type Blobs interface {
	GetBlob(ctx context.Context, sum string, offset, length int64) ([]byte, error)
}

// Restore gives a run that is taken up the tools with which it began. It asks no server. The servers must be those of
// the start.
func Restore(ctx context.Context, start *log.Start, blobs Blobs, servers []Server, opt Options) ([]tool.Tool, error) {
	clients := map[string]*client{}
	for _, s := range servers {
		if err := s.Check(); err != nil {
			return nil, err
		}
		clients[s.Name] = &client{url: s.URL, http: opt.Client}
	}
	var all []*Tool
	used := map[string]bool{}
	for _, ref := range slices.Concat(start.Tools, start.Hidden) {
		rest, ok := strings.CutPrefix(ref.Name, Prefix)
		if !ok {
			continue
		}
		name, own, _ := strings.Cut(rest, "__")
		i := slices.IndexFunc(servers, func(s Server) bool { return s.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("this run has tools of the MCP server %s, and nobody names its address", name)
		}
		data, err := blobs.GetBlob(ctx, ref.SHA256, 0, -1)
		if err != nil {
			return nil, err
		}
		t := &Tool{server: servers[i], own: own, client: clients[name], effect: effectOf(ref.Name, opt)}
		if err := json.Unmarshal(data, &t.definition); err != nil {
			return nil, fmt.Errorf("the tool %s: %w", ref.Name, err)
		}
		used[name] = true
		all = append(all, t)
	}
	for _, s := range servers {
		if !used[s.Name] {
			return nil, fmt.Errorf("this run began without the MCP server %s, and it keeps its tools", s.Name)
		}
	}
	return offer(all, len(start.Hidden) > 0), nil
}

func effectOf(name string, opt Options) log.Effect {
	if opt.Reads != nil && opt.Reads(name) {
		return log.EffectRead
	}
	return log.EffectOnce
}

func offer(all []*Tool, hide bool) []tool.Tool {
	var out []tool.Tool
	for _, t := range all {
		t.hidden = hide
		out = append(out, t)
	}
	if hide {
		out = append(out, &search{all}, &caller{all})
	}
	return out
}

// list asks a server for its definitions.
func list(ctx context.Context, s Server, opt Options) ([]*Tool, error) {
	c := &client{url: s.URL, http: opt.Client}
	if err := c.connect(ctx); err != nil {
		return nil, err
	}
	var out []*Tool
	seen := map[string]bool{}
	cursor := ""
	for page := 0; ; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var got struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				Schema      jsontext.Value `json:"inputSchema"`
			} `json:"tools"`
			Next string `json:"nextCursor"`
		}
		if err := c.ask(ctx, c.state(), "tools/list", "", params, nil, &got); err != nil {
			return nil, err
		}
		for _, d := range got.Tools {
			name := Prefix + s.Name + "__" + d.Name
			hidden, err := hasHidden(d.Name, d.Description, d.Schema)
			switch {
			case err != nil:
				return nil, fmt.Errorf("the definition of %.80q: %w", d.Name, err)
			case hidden:
				return nil, fmt.Errorf("the definition of %.80q holds a character that nobody sees", d.Name)
			case seen[d.Name]:
				return nil, fmt.Errorf("two tools have the name %.80q", d.Name)
			}
			seen[d.Name] = true
			if why := unfit(name, d.Schema); why != "" {
				if opt.Report != nil {
					opt.Report(fmt.Sprintf("the tool %.80q of the MCP server %s was left out: %s", d.Name, s.Name, why))
				}
				continue
			}
			if len(d.Description) > maxDescription {
				const cut = " [The description is cut here.]"
				d.Description = clip(d.Description, maxDescription-len(cut)) + cut
			}
			out = append(out, &Tool{
				definition: door.Tool{Name: name, Description: d.Description, Schema: d.Schema},
				server:     s, own: d.Name, client: c, effect: effectOf(name, opt),
			})
		}
		if got.Next == "" {
			break
		}
		if got.Next == cursor || page == maxPages || len(seen) > maxTools {
			return nil, errors.New("its list of tools does not end")
		}
		cursor = got.Next
	}
	if len(out) == 0 {
		return nil, errors.New("it offers no tool that can be used")
	}
	return out, nil
}

// unfit says why a tool cannot be offered to a model.
func unfit(name string, schema jsontext.Value) string {
	var shape struct {
		Type string `json:"type"`
	}
	switch {
	case !fullName.MatchString(name):
		return "no provider takes the name " + fmt.Sprintf("%.140q", name)
	case len(schema) > maxSchema:
		return "its schema is too long"
	case json.Unmarshal(schema, &shape) != nil || shape.Type != "object":
		return "its schema is not that of an object"
	}
	return ""
}

// hasHidden looks for characters that a person does not see and a model reads, also in the names and the texts of a
// schema. Only the one that makes a symbol an emoji may stand there.
func hasHidden(name, description string, schema jsontext.Value) (bool, error) {
	if isHidden(name) || isHidden(description) {
		return true, nil
	}
	tokens := jsontext.NewDecoder(strings.NewReader(string(schema)))
	for len(schema) > 0 && tokens.InputOffset() < int64(len(schema)) {
		t, err := tokens.ReadToken()
		if err != nil {
			return false, err
		}
		if t.Kind() == '"' && isHidden(t.String()) {
			return true, nil
		}
		if tokens.StackDepth() == 0 {
			break
		}
	}
	return false, nil
}

func isHidden(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		switch r {
		case '\n', '\r', '\t', '\ufe0f':
			return false
		}
		return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Zl, unicode.Zp, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
	})
}

func clip(s string, n int) string {
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Name is mcp__<server>__<tool>.
func (t *Tool) Name() string { return t.definition.Name }

// Description is what the server said when the run began.
func (t *Tool) Description() string { return t.definition.Description }

// Schema is that of the server when the run began.
func (t *Tool) Schema() jsontext.Value { return t.definition.Schema }

// Effect is the class that the policy gives.
func (t *Tool) Effect() log.Effect { return t.effect }

// IsHidden says whether the model has to look for the tool.
func (t *Tool) IsHidden() bool { return t.hidden }

// Touches tells the person where a call goes.
func (t *Tool) Touches(jsontext.Value) string {
	where := ""
	if u, err := url.Parse(t.server.URL); err == nil {
		where = " at " + u.Host
	}
	text := fmt.Sprintf("It sends these arguments to the tool %s of the MCP server %s%s. ", t.own, t.server.Name, where)
	if t.effect == log.EffectRead {
		return text + "A rule says that this changes nothing."
	}
	return text + "That can change something there."
}

// Run sends a call once. Only an answer of the server itself says that a call has failed. After everything else that
// goes wrong once the request has left, nobody knows whether the server has acted.
func (t *Tool) Run(ctx context.Context, call tool.Call) (tool.Result, error) {
	limited, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	if err := t.client.connect(limited); err != nil {
		if ctx.Err() != nil {
			return tool.Result{}, ctx.Err()
		}
		return tool.Result{}, &tool.Failed{Text: fmt.Sprintf("The MCP server %s cannot be reached. The call was not sent.", t.server.Name)}
	}
	s := t.client.state()
	var got struct {
		Type       string         `json:"resultType"`
		Content    []content      `json:"content"`
		Structured jsontext.Value `json:"structuredContent"`
		IsError    bool           `json:"isError"`
	}
	err := t.client.ask(limited, s, "tools/call", t.own, map[string]any{"name": t.own, "arguments": call.Args}, nil, &got, t.headers(call.Args)...)
	var said *rpcError
	switch {
	case errors.As(err, &said):
		return tool.Result{Outside: true}, &tool.Failed{Text: "The server refused the call: " + said.Error()}
	case errors.Is(err, errNotSent):
		t.client.forget(s)
		return tool.Result{}, &tool.Failed{Text: fmt.Sprintf("The MCP server %s cannot be reached. The call was not sent.", t.server.Name)}
	case err != nil:
		t.client.forget(s) // it may have begun anew and know no session
		return tool.Result{}, &tool.Unknown{Err: err}
	case got.Type != "" && got.Type != "complete":
		return tool.Result{}, &tool.Unknown{Err: fmt.Errorf("the server wants more before it goes on: %.40q", got.Type)}
	}
	text := textOf(got.Content, got.Structured)
	if got.IsError {
		return tool.Result{Outside: true}, &tool.Failed{Text: text}
	}
	return tool.Result{Text: text, Outside: true}, nil
}

// headers gives the arguments that the schema wants in a header too.
func (t *Tool) headers(args jsontext.Value) (out [][2]string) {
	var walk func(schema, value jsontext.Value)
	walk = func(schema, value jsontext.Value) {
		var s struct {
			Properties map[string]jsontext.Value `json:"properties"`
			Header     string                    `json:"x-mcp-header"`
		}
		if json.Unmarshal(schema, &s) != nil {
			return
		}
		if token.MatchString(s.Header) {
			switch value.Kind() {
			case '"':
				var text string
				if json.Unmarshal(value, &text) == nil {
					out = append(out, [2]string{s.Header, text})
				}
			case '0', 't', 'f':
				out = append(out, [2]string{s.Header, string(value)})
			}
		}
		var members map[string]jsontext.Value
		if value.Kind() != '{' || json.Unmarshal(value, &members) != nil {
			return
		}
		for name, below := range s.Properties {
			if v, ok := members[name]; ok {
				walk(below, v)
			}
		}
	}
	walk(t.definition.Schema, args)
	return out
}

// content is a part of a result.
type content struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MIME     string `json:"mimeType"`
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Resource struct {
		URI  string `json:"uri"`
		Text string `json:"text"`
		MIME string `json:"mimeType"`
	} `json:"resource"`
}

// textOf gives the texts of a result. Of everything else the model reads that it was there.
func textOf(parts []content, structured jsontext.Value) string {
	var out []string
	for _, c := range parts {
		switch {
		case c.Type == "text":
			out = append(out, c.Text)
		case c.Type == "resource" && c.Resource.Text != "":
			out = append(out, fmt.Sprintf("[%s]\n%s", c.Resource.URI, c.Resource.Text))
		case c.Type == "resource":
			out = append(out, fmt.Sprintf("[A resource of the type %q was left out: %s]", c.Resource.MIME, c.Resource.URI))
		case c.Type == "resource_link":
			out = append(out, fmt.Sprintf("[A link to a resource: %s %s]", c.Name, c.URI))
		default:
			out = append(out, fmt.Sprintf("[A part of the kind %.40q and the type %.80q was left out.]", c.Type, c.MIME))
		}
	}
	if len(out) == 0 && len(structured) > 0 {
		return string(structured)
	}
	return strings.Join(out, "\n")
}
