package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

func runs(t *testing.T, args ...string) (code int, out, errs string) {
	t.Helper()
	var o, e bytes.Buffer
	code = command(t.Context(), args, streams{out: &o, errs: &e})
	return code, o.String(), e.String()
}

func TestCommands(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "sleipnir undo"}, {[]string{"fly"}, 2, `no command "fly"`}, {[]string{"help"}, 0, "Apache License 2.0"}, {[]string{"version"}, 0, "sleipnir dev, Apache License 2.0"},
		{[]string{"undo"}, 2, "--root"}, {[]string{"undo", "--root", ".", "--log", "x.txt"}, 2, "--log"}, {[]string{"undo", "--root", ".", "--log", "none.jsonl"}, 1, "sleipnir undo:"}, {[]string{"undo", "--flag"}, 2, "flag"},
	} {
		if code, out, errs := runs(t, c.args...); code != c.code || !strings.Contains(out+errs, c.want) {
			t.Errorf("%v: %d, %s%s", c.args, code, out, errs)
		}
	}
}

func TestUndo(t *testing.T) {
	dir, logs, id := t.TempDir(), t.TempDir(), log.NewRunID()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := log.CreateFile(t.Context(), logs, id)
	if err != nil {
		t.Fatal(err)
	}
	blob := func(s string) string {
		sum, err := store.PutBlob(t.Context(), []byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	after := sha256.Sum256([]byte("new"))
	args := `{"path":"f","content":"new"}`
	for i, body := range []log.Body{
		&log.Start{Run: id, Program: "0", Fmt: 1, Model: "m", Door: "d", Limits: log.Limits{Turns: 1, Minutes: 1, ModelCalls: 1}, System1: blob("s"), System2: []string{}, Tools: []log.ToolRef{}, Policies: []string{}},
		&log.User{Text: "Go."},
		&log.ModelStart{Call: 1},
		&log.Assistant{Raw: blob("raw"), Blocks: []log.Block{{Type: log.BlockToolCall, Call: "a", Tool: "write", Args: args}}, Stop: log.StopTools},
		&log.ToolStart{For: log.CallRef{Answer: 4}, Tool: "write", Call: "a", Effect: log.EffectRepeat, ArgsSHA256: blob(args), Before: blob("old"), After: hex.EncodeToString(after[:])},
		&log.ToolEnd{Start: 5, Outcome: log.OutcomeOK},
	} {
		if _, err := store.Append(t.Context(), uint64(i+1), log.NewEntry(time.Now(), body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	undo := []string{"undo", "--root", dir, "--log", filepath.Join(logs, id+".jsonl")}
	if code, out, errs := runs(t, undo...); code != 0 || out != "put back: \"f\"\n" {
		t.Errorf("%d, %q, %q", code, out, errs)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "f")); err != nil || string(data) != "old" {
		t.Errorf("the file holds %q, %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runs(t, undo...); code != 1 || !strings.Contains(errs, `left as it is: "f"`) {
		t.Errorf("%d, %q", code, errs)
	}
}
