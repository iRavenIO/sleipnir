package fetch

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/dial"
)

const page = `<!doctype html><html><head><title>A  title</title><style>p{}</style><script>var x = "<p>no</p>"</script></head>
<body><h1>Head</h1><p>One <b>two</b>,
three.<br>Four &amp; five <a href="/next?a=1&amp;b=2">the next</a>.</p><!-- hidden --><noscript>none</noscript>
<ul><li>a</li><li><a href="#top">b</a></li></ul><pre>x
  y</pre><table><tr><td>1</td><td>2</td></tr></table></body></html>`

const pageText = `A title
Head
One two, three.
Four & five the next (http://HOST/next?a=1&b=2).
a
b
x
  y
| 1 | 2`

func serve(t *testing.T, h http.HandlerFunc) (*Tool, string) {
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	dial.AllowForTest(t, server.Listener.Addr().String())
	u := url.URL{Host: server.Listener.Addr().String()}
	return New(&dial.Dialer{Lookup: func(_ context.Context, name string) ([]netip.Addr, error) {
		if name == "private.example" {
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}}), "page.example:" + u.Port()
}

func run(t *testing.T, f *Tool, address string) (string, error) {
	t.Helper()
	args, err := json.Marshal(map[string]string{"url": address})
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.Run(t.Context(), tool.Call{Args: args})
	return r.Text, err
}

func TestPages(t *testing.T) {
	f, host := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Cookie") != "" || r.Header.Get("User-Agent") != "sleipnir" {
			t.Errorf("got %s with %v", r.Method, r.Header)
		}
		w.Header().Set("Set-Cookie", "a=b")
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
		case "/latin":
			w.Header().Set("Content-Type", "text/plain; charset=iso-8859-1")
			_, _ = w.Write([]byte("caf\xe9"))
		case "/json":
			w.Header().Set("Content-Type", "application/ld+json")
			_, _ = w.Write([]byte(`{"a": "<b>"}`))
		case "/image":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG"))
		case "/long":
			w.Header().Set("Content-Type", "text/plain")
			for range 6 {
				_, _ = w.Write([]byte(strings.Repeat("x", 1<<20)))
			}
		case "/slash":
			http.Redirect(w, r, "/slash/", http.StatusMovedPermanently)
		case "/slash/":
			_, _ = w.Write([]byte("with a slash"))
		case "/around":
			http.Redirect(w, r, "/around", http.StatusFound)
		case "/other":
			http.Redirect(w, r, "/html", http.StatusFound)
		case "/inside":
			http.Redirect(w, r, "http://private.example/inside", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	})
	for path, want := range map[string]string{
		"/html":      strings.ReplaceAll(pageText, "HOST", host),
		"/html#part": strings.ReplaceAll(pageText, "HOST", host),
		"/latin":     "café",
		"/json":      `{"a": "<b>"}`,
		"/slash":     "with a slash",
	} {
		got, err := run(t, f, "http://"+host+path)
		if _, text, _ := strings.Cut(got, "\n"); err != nil || text != want {
			t.Errorf("%s: %v, got\n%s\nwant\n%s", path, err, text, want)
		}
	}
	long, err := run(t, f, "http://"+host+"/long")
	if err != nil || strings.Count(long, "x") < maxPage || len(long) > maxPage+200 || !strings.Contains(long[:200], "longer than 5 MiB") {
		t.Errorf("the long page has %d bytes, %v", len(long), err)
	}
	for address, want := range map[string]string{
		"http://" + host + "/image":                   "no text",
		"http://" + host + "/none":                    "404 Not Found",
		"http://" + host + "/around":                  "again and again",
		"http://" + host + "/other":                   "http://" + host + "/html",
		"http://" + host + "/inside":                  "http://private.example/inside",
		"http://private.example/inside":               "public internet",
		"http://2130706433/":                          "public internet",
		"https://a:b@example.org/":                    "password",
		"ftp://example.org/":                          "http://",
		"file:///etc/passwd":                          "http://",
		"http://exämple.org/":                         "ASCII",
		"http:///x":                                   "host",
		"http://a\x7f/":                               "no address",
		"http://h/" + strings.Repeat("x", maxAddress): "too long",
	} {
		_, err := run(t, f, address)
		var failed *tool.Failed
		if !errors.As(err, &failed) || !strings.Contains(failed.Text, want) {
			t.Errorf("%.60s: got %v, want %q", address, err, want)
		}
	}
	for _, args := range []string{`{}`, `{"url":1}`, `{"url":"http://a/","method":"POST"}`} {
		if _, err := f.Address(jsontext.Value(args)); err == nil {
			t.Errorf("%s was taken", args)
		}
	}
	if s := f.Touches(jsontext.Value(`{"url":"https://Example.org/a?b=c#d"}`)); s != "It reads the page https://example.org/a?b=c" {
		t.Errorf("got %q", s)
	}
}

// A line that breaks says nothing about the page, so the loop may try again. A run that stops waits for no page.
func TestABrokenLine(t *testing.T) {
	hang := make(chan struct{})
	f, host := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hang" {
			<-hang
			return
		}
		w.Header().Set("Content-Length", "100")
		_, _ = fmt.Fprint(w, "half")
	})
	defer close(hang)
	_, err := run(t, f, "http://"+host+"/")
	var failed *tool.Failed
	if err == nil || errors.As(err, &failed) {
		t.Errorf("got %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := f.Run(ctx, tool.Call{Args: jsontext.Value(fmt.Sprintf(`{"url":"http://%s/hang"}`, host))}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}
}

func FuzzPlain(f *testing.F) {
	f.Add([]byte(page))
	f.Add([]byte("<pre><a href=x><script>"))
	base := &url.URL{Scheme: "http", Host: "h"}
	f.Fuzz(func(_ *testing.T, b []byte) { plain(b, base) })
}

// No address leads to the door where events come in, in whatever way it is written and also through a redirect.
func TestTheOwnDoor(t *testing.T) {
	var asked []string
	f, host := serve(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if r.URL.Path == "/odin/dagr/out" {
			http.Redirect(w, r, "/odin/dagr/in/abc", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello"))
	})
	f.Own = &url.URL{Scheme: "https", Host: "Page.Example", Path: "/odin/"}
	for _, path := range []string{"/odin/dagr/in/abc", "/odin/dagr/in", "/odin//dagr/./in/abc", "/odin/x/../dagr/in/abc", "/odin/%64agr/in/abc",
		"/odin/dagr%2Fin%2Fabc", "/odin/DAGR/in/abc", `/odin/dagr\in/abc`, "/odin/dagr/in/abc?a=1#b"} {
		if text, err := run(t, f, "http://"+host+path); err == nil || !strings.Contains(err.Error(), "takes events that start runs") {
			t.Errorf("%s: %q, %v", path, text, err)
		}
	}
	dotted := strings.Replace(host, "page.example", "PAGE.example.", 1)
	if _, err := run(t, f, "http://"+dotted+"/odin/dagr/in/abc"); err == nil || !strings.Contains(err.Error(), "takes events") {
		t.Errorf("with a dot behind the host: %v", err)
	}
	if len(asked) != 0 {
		t.Errorf("the door was asked for %v", asked)
	}
	// A redirect to it comes back as an address, and the next call is refused.
	if _, err := run(t, f, "http://"+host+"/odin/dagr/out"); err == nil || !strings.Contains(err.Error(), "Nothing was read from there") {
		t.Errorf("a redirect: %v", err)
	}
	for _, path := range []string{"/odin/dagr/index", "/odin/dagr/v1/triggers", "/dagr/in/abc"} {
		if _, err := run(t, f, "http://"+host+path); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
	if len(asked) != 4 {
		t.Errorf("asked for %v", asked)
	}
}
