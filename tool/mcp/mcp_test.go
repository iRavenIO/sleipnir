package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/dial"
	"github.com/iRavenIO/sleipnir/tool/mcp/standin"
)

const object = `{"type":"object","properties":{"to":{"type":"string"}}}`

func some(names ...string) (out []standin.Tool) {
	for _, n := range names {
		out = append(out, standin.Tool{Name: n, Description: "Does " + n + ".", Schema: jsontext.Value(object)})
	}
	return out
}

func serve(t *testing.T, h http.Handler) []Server {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	dial.AllowForTest(t, server.Listener.Addr().String())
	return []Server{{"post", server.URL + "/mcp"}}
}

func options(reads ...string) Options {
	return Options{Client: (&dial.Dialer{}).Client(), Reads: func(name string) bool { return slices.Contains(reads, name) }}
}

func open(t *testing.T, h http.Handler, opt Options) []tool.Tool {
	t.Helper()
	tools, err := Open(t.Context(), serve(t, h), opt)
	if err != nil {
		t.Fatal(err)
	}
	return tools
}

func run(t *testing.T, one tool.Tool) (tool.Result, error) {
	t.Helper()
	return one.Run(t.Context(), tool.Call{Name: "slr_x/1", Args: jsontext.Value(`{"to":"you"}`)})
}

func TestBothKindsOfServer(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			s := &standin.Server{Legacy: legacy, Stream: stream, Tools: some("send", "look", "find"), PerPage: 2}
			tools := open(t, s, options("mcp__post__look"))
			if len(tools) != 3 || tools[0].Name() != "mcp__post__send" || tools[0].Effect() != log.EffectOnce || tools[1].Effect() != log.EffectRead {
				t.Fatalf("got %v", tools)
			}
			got, err := run(t, tools[0])
			if err != nil || got.Text != "send ran 1 times" || !got.Outside {
				t.Errorf("legacy %v, stream %v: %+v, %v", legacy, stream, got, err)
			}
			// A server that has forgotten the session did not run the call, but nobody here can know that.
			s.EndSessions()
			_, err = run(t, tools[0])
			if unknown := (*tool.Unknown)(nil); errors.As(err, &unknown) != legacy {
				t.Errorf("legacy %v: after the end of the session: %v", legacy, err)
			}
			if got, err := run(t, tools[0]); err != nil || !got.Outside {
				t.Errorf("legacy %v: after that: %+v, %v", legacy, got, err)
			}
			if w := s.Wrong(); len(w) != 0 {
				t.Errorf("legacy %v: %q", legacy, w)
			}
		}
	}
}

func TestWhatAnAnswerSays(t *testing.T) {
	for name, c := range map[string]struct {
		answer, text    string
		failed, unknown bool
	}{
		"texts":      {answer: `"result":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`, text: "a\nb"},
		"structured": {answer: `"result":{"content":[],"structuredContent":{"n":1}}`, text: `{"n":1}`},
		"an image":   {answer: `"result":{"content":[{"type":"image","data":"AAAA","mimeType":"image/png"}]}`, text: `[A part of the kind "image" and the type "image/png" was left out.]`},
		"a resource": {answer: `"result":{"content":[{"type":"resource","resource":{"uri":"a://b","text":"c"}}]}`, text: "[a://b]\nc"},
		"isError":    {answer: `"result":{"content":[{"type":"text","text":"no stamp"}],"isError":true}`, text: "no stamp", failed: true},
		"an error":   {answer: `"error":{"code":-32000,"message":"closed"}`, text: "The server refused the call: closed (-32000)", failed: true},
		"more input": {answer: `"result":{"resultType":"input_required","inputRequests":{}}`, unknown: true},
		"both":       {answer: `"result":{},"error":{"code":1,"message":"x"}`, unknown: true},
		"neither":    {answer: `"other":1`, unknown: true},
		"no content": {answer: `"result":{"content":7}`, unknown: true},
	} {
		s := &standin.Server{Tools: some("send"), Answer: func(string, jsontext.Value) string { return c.answer }}
		got, err := run(t, open(t, s, options())[0])
		var failed *tool.Failed
		var unknown *tool.Unknown
		if errors.As(err, &failed) != c.failed || errors.As(err, &unknown) != c.unknown || got.Outside == c.unknown {
			t.Errorf("%s: %+v, %v", name, got, err)
			continue
		}
		if c.failed {
			got.Text = failed.Text
		}
		if got.Text != c.text {
			t.Errorf("%s: %q", name, got.Text)
		}
	}
}

// Whatever goes wrong behind the first byte, the client sends a call once and says that nobody knows.
func TestALostAnswer(t *testing.T) {
	for name, first := range map[string]func(w http.ResponseWriter){
		"a cut line":    standin.Cut,
		"a bad gateway": standin.BadGateway,
		"a time":        func(w http.ResponseWriter) { w.WriteHeader(http.StatusGatewayTimeout) },
		"a redirect": func(w http.ResponseWriter) {
			w.Header().Set("Location", "/mcp")
			w.WriteHeader(http.StatusTemporaryRedirect)
		},
		"a page": func(w http.ResponseWriter) { _, _ = io.WriteString(w, "<html>") },
		"half a stream": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",")
		},
		"too much": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(make([]byte, maxAnswer+1))
		},
		"another id": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":99,"result":{"content":[]}}`)
		},
		"accepted": func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) },
	} {
		s := &standin.Server{Tools: some("send"), First: first}
		_, err := run(t, open(t, s, options())[0])
		if unknown := (*tool.Unknown)(nil); !errors.As(err, &unknown) || s.Ran("send") != 1 {
			t.Errorf("%s: %v, ran %d times", name, err, s.Ran("send"))
		}
	}
}

func TestACallThatWasNotSent(t *testing.T) {
	s := &standin.Server{Tools: some("send")}
	server := httptest.NewServer(s)
	dial.AllowForTest(t, server.Listener.Addr().String())
	tools, err := Open(t.Context(), []Server{{"post", server.URL}}, options())
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	_, err = run(t, tools[0])
	if failed := (*tool.Failed)(nil); !errors.As(err, &failed) {
		t.Errorf("got %v", err)
	}
	// Without leave of the test the checked dial refuses an address of this machine.
	if _, err := Open(t.Context(), []Server{{"post", "http://127.0.0.1:1/mcp?key=hunter2"}}, options()); !errors.Is(err, dial.ErrRefused) || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("got %v", err)
	}
}

func TestDefinitionsOfAHostileServer(t *testing.T) {
	with := func(change func(t *standin.Tool)) []standin.Tool {
		tools := some("look", "send")
		change(&tools[1])
		return tools
	}
	for name, tools := range map[string][]standin.Tool{
		"a hidden letter":             with(func(t *standin.Tool) { t.Description = "Sends\u200b it." }),
		"a tag":                       with(func(t *standin.Tool) { t.Description = "Sends it.\U000E0041" }),
		"another direction":           with(func(t *standin.Tool) { t.Description = "\u202eSends it." }),
		"one in the schema":           with(func(t *standin.Tool) { t.Schema = jsontext.Value(`{"type":"object","description":"\u2060"}`) }),
		"one in a name of the schema": with(func(t *standin.Tool) { t.Schema = jsontext.Value(`{"type":"object","properties":{"a\u00ad":{}}}`) }),
		"two equal names":             with(func(t *standin.Tool) { t.Name = "look" }),
		"nothing":                     {},
		"nothing that fits":           {{Name: "a.b", Schema: jsontext.Value(object)}},
	} {
		if got, err := Open(t.Context(), serve(t, &standin.Server{Tools: tools}), options()); err == nil {
			t.Errorf("%s: %v", name, got)
		}
	}
	for name, tools := range map[string][]standin.Tool{
		"a name with a dot": with(func(t *standin.Tool) { t.Name = "a.b" }),
		"a long name":       with(func(t *standin.Tool) { t.Name = strings.Repeat("a", 60) }),
		"no object":         with(func(t *standin.Tool) { t.Schema = jsontext.Value(`{"type":"string"}`) }),
		"a list":            with(func(t *standin.Tool) { t.Schema = jsontext.Value(`[]`) }),
	} {
		reports, opt := 0, options()
		opt.Report = func(string) { reports++ }
		if got := open(t, &standin.Server{Tools: tools}, opt); len(got) != 1 || reports != 1 {
			t.Errorf("%s: %v, %d reports", name, got, reports)
		}
	}
	long := with(func(t *standin.Tool) { t.Description = "⚠️ " + strings.Repeat("é", 2000) })
	got := open(t, &standin.Server{Tools: long}, options())[1].Description()
	if len(got) > maxDescription || !strings.HasSuffix(got, "é [The description is cut here.]") {
		t.Errorf("%d bytes: %s", len(got), got[len(got)-50:])
	}
}

type blobs map[string][]byte

func (b blobs) GetBlob(_ context.Context, sum string, _, _ int64) ([]byte, error) { return b[sum], nil }

func TestRestore(t *testing.T) {
	s := &standin.Server{Tools: some("send")}
	servers := serve(t, s)
	start := &log.Start{Tools: []log.ToolRef{{Name: "read", SHA256: "0"}, {Name: "mcp__post__send", SHA256: "1"}}}
	kept := blobs{"1": []byte(`{"name":"mcp__post__send","description":"Old.","schema":{"type":"object"}}`)}
	tools, err := Restore(t.Context(), start, kept, servers, options())
	if err != nil || len(tools) != 1 || tools[0].Description() != "Old." || len(s.Methods()) != 0 {
		t.Fatalf("%v, %v, asked %q", tools, err, s.Methods())
	}
	if got, err := run(t, tools[0]); err != nil || got.Text != "send ran 1 times" {
		t.Errorf("%+v, %v", got, err)
	}
	if _, err := Restore(t.Context(), start, kept, nil, options()); err == nil {
		t.Error("the address is missing")
	}
	if _, err := Restore(t.Context(), start, kept, append(servers, Server{"more", servers[0].URL}), options()); err == nil {
		t.Error("a server was added")
	}
}

func TestArgumentsInAHeader(t *testing.T) {
	tools := some("send")
	tools[0].Schema = jsontext.Value(`{"type":"object","properties":{"to":{"type":"string","x-mcp-header":"Region"},"n":{"type":"integer","x-mcp-header":"bad name"}}}`)
	s := &standin.Server{Tools: tools}
	one := open(t, s, options())[0]
	for to, want := range map[string]string{"eu": "eu", "é": "=?base64?w6k=?=", " a": "=?base64?IGE=?="} {
		if _, err := one.Run(t.Context(), tool.Call{Args: jsontext.Value(fmt.Sprintf(`{"to":%q,"n":1}`, to))}); err != nil {
			t.Fatal(err)
		}
		if got := s.Header().Get("Mcp-Param-Region"); got != want {
			t.Errorf("%q came as %q", to, got)
		}
	}
}

func TestManyTools(t *testing.T) {
	names := []string{}
	for i := range MaxOffered + 1 {
		names = append(names, fmt.Sprintf("tool%d", i))
	}
	if got := open(t, &standin.Server{Tools: some(names[1:]...)}, options()); len(got) != MaxOffered {
		t.Errorf("%d tools", len(got))
	}
	tools := open(t, &standin.Server{Tools: append(some(names[1:]...), standin.Tool{Name: "letter", Description: "Sends mail.", Schema: jsontext.Value(object)})}, options())
	find, call := tools[len(tools)-2], tools[len(tools)-1]
	if len(tools) != MaxOffered+3 || !tools[0].(tool.Hidden).IsHidden() || find.Name() != tool.SearchName || call.Name() != tool.CallName {
		t.Fatalf("%d tools", len(tools))
	}
	search := func(words string) string {
		got, err := find.Run(t.Context(), tool.Call{Args: jsontext.Value(fmt.Sprintf(`{"words":%q}`, words))})
		if err != nil {
			t.Fatal(err)
		}
		return got.Text
	}
	if got := search("send MAIL"); !strings.Contains(got, `"name":"mcp__post__letter"`) || !strings.Contains(got, `"to"`) || strings.Count(got, "\n") != 1 {
		t.Errorf("got %s", got)
	}
	if got := search("tool"); strings.Count(got, "\n") != maxFound {
		t.Errorf("got %s", got)
	}
	if got := search("nowhere"); !strings.Contains(got, "mcp__post__tool7, ") {
		t.Errorf("got %s", got)
	}
	inner := 0
	for args, want := range map[string]string{
		`{"name":"mcp__post__letter","arguments":{"to":"you"}}`: "",
		`{"name":"read","arguments":{}}`:                        "no tool with the name",
		`{"name":"mcp__post__letter"}`:                          "arguments is an object",
	} {
		got, err := call.Run(t.Context(), tool.Call{Args: jsontext.Value(args), Inner: func(_ context.Context, name string, args jsontext.Value) (tool.Inner, error) {
			inner++
			return tool.Inner{Outcome: log.OutcomeOK, Text: name + string(args)}, nil
		}})
		if want == "" && (err != nil || got.Text != `mcp__post__letter{"to":"you"}`) || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %+v, %v", args, got, err)
		}
	}
	if inner != 1 {
		t.Errorf("%d inner calls", inner)
	}
}
