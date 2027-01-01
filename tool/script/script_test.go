package script

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

// TestMain is the child too. One that finds anything in its environment does not begin.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == childArg {
		for _, v := range os.Environ() {
			if runtime.GOOS != "windows" || !strings.HasPrefix(strings.ToUpper(v), "SYSTEMROOT=") {
				os.Exit(3)
			}
		}
	}
	Child()
	os.Setenv("SECRET", "hunter2")
	os.Exit(m.Run())
}

// try runs a program. Its tools give back their names and arguments; the tool bad fails, and lost is unknown.
func try(ctx context.Context, t *testing.T, source string) (text string, groups []int, err error) {
	t.Helper()
	args, err := json.Marshal(map[string]string{"source": source})
	if err != nil {
		t.Fatal(err)
	}
	together := func(_ context.Context, calls []tool.InnerCall) (out []tool.Inner, err error) {
		groups = append(groups, len(calls))
		for _, c := range calls {
			in := tool.Inner{Outcome: log.OutcomeOK, Text: c.Tool + string(c.Args)}
			switch c.Tool {
			case "bad":
				in = tool.Inner{Outcome: log.OutcomeDenied, Text: "no"}
			case "lost":
				in = tool.Inner{Outcome: log.OutcomeUnknown, Text: "lost"}
			case "stop":
				return nil, errStop
			}
			out = append(out, in)
		}
		return out, nil
	}
	one := New(os.Args[0], []string{"read", "bad", "lost", "stop", "mcp__x__a-b", "load"})
	got, err := one.Run(ctx, tool.Call{Args: args, Together: together})
	if failed := (*tool.Failed)(nil); errors.As(err, &failed) {
		return failed.Text, groups, err
	}
	return got.Text, groups, err
}

var errStop = errors.New("the run stops")

func TestWhatAProgramCanDo(t *testing.T) {
	for source, want := range map[string]string{
		`print(read(path="a", n=[1, 2.5, None, True]).text)`:                               "read{\"n\":[1,2.5,null,true],\"path\":\"a\"}\n",
		`print(call("mcp__x__a-b", **{"x-y": {"b": 1, "a": "é"}}).text)`:                   "mcp__x__a-b{\"x-y\":{\"a\":\"é\",\"b\":1}}\n",
		"r = bad()\nprint(r.ok, r.unknown, r.text)\nr = lost()\nprint(r.ok, r.unknown)":    "False False no\nFalse True\n",
		`print([r.text for r in together([("read", {"path": p}) for p in ["a", "b"]])])`:   `["read{\"path\":\"a\"}", "read{\"path\":\"b\"}"]` + "\n",
		"n = 0\nwhile n < 3:\n  n += 1\nprint(n, len(set([1, 1])), json.decode('[1]')[0])": "3 1 1\n",
		"def f(x):\n  return x * 2\nprint(f(4))":                                           "8\n",
		"x = 1":                                                                            "The program has ended and printed nothing.",
		`print(json.decode(read(path="a").text[4:])["path"], together([]))`:                "a []\n",
	} {
		if got, _, err := try(t.Context(), t, source); err != nil || got != want {
			t.Errorf("%s\ngave %q, %v", source, got, err)
		}
	}
	if _, groups, err := try(t.Context(), t, "read()\ntogether([(\"read\", {})] * 3)"); err != nil || !slices.Equal(groups, []int{1, 3}) {
		t.Errorf("the groups %v, %v", groups, err)
	}
}

// Each of these ends with an error that the model can read.
func TestWhatAProgramCannotDo(t *testing.T) {
	for source, want := range map[string]string{
		"while True:\n  pass":                         "more than a million steps",
		"x = [1]\nwhile True:\n  x = x + x":           "256 MiB",
		"x = [1]\nwhile True:\n  x.extend(list(x))":   "256 MiB",
		"x = 'a' * (1 << 29)\ny = x + x":              "256 MiB",
		`open("/etc/passwd")`:                         "undefined: open",
		`load("os", "environ")`:                       "load not implemented",
		"import os":                                   "got",
		"def f():\n  f()\nf()":                        "called recursively",
		"print('before')\nread(path='a')\nfail('no')": "no\nThe calls that it made before that have run. It had printed:\nbefore\n",
		`read("a")`:                                   "named arguments only",
		`call("read", "a")`:                           "named arguments only",
		`together(["read"])`:                          "pairs",
		`read(f=len)`:                                 "the arguments of read",
		"while True:\n  print('a' * 1000000)":         "more than 4 MiB",
		strings.Repeat("#", maxSource+1):              "more than 64 KiB",
		"":                                            "source is missing",
	} {
		began := time.Now()
		got, _, err := try(t.Context(), t, source)
		if failed := (*tool.Failed)(nil); !errors.As(err, &failed) || !strings.Contains(got, want) {
			t.Errorf("%.80s\ngave %.300q, %v", source, got, err)
		}
		if took := time.Since(began); took > 20*time.Second {
			t.Errorf("%.80s\ntook %s", source, took)
		}
	}
}

func TestTheRunStopsAProgram(t *testing.T) {
	if _, _, err := try(t.Context(), t, "stop()"); !errors.Is(err, errStop) {
		t.Errorf("got %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	// Each step is a long one, so the limit of the steps would come late.
	if _, _, err := try(ctx, t, "x = 'a' * 10000000\nwhile True:\n  x.count('b')"); err == nil || time.Since(began) > 5*time.Second {
		t.Errorf("got %v after %s", err, time.Since(began))
	}
	if _, err := New("/nowhere", nil).Run(t.Context(), tool.Call{Args: jsontext.Value(`{"source":"x = 1"}`)}); err == nil {
		t.Error("no child and no error")
	}
}

func TestTheSameProgramMakesTheSameCalls(t *testing.T) {
	const source = "d = {k: hash(k) for k in ['z', 'a', 'm']}\nfor k in d:\n  read(path=k, n=d[k], s=sorted(set(d)))\nprint(d, 0.1 + 0.2)"
	first, _, err := try(t.Context(), t, source)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if again, _, err := try(t.Context(), t, source); err != nil || again != first {
			t.Errorf("%q, %v, and before %q", again, err, first)
		}
	}
}
