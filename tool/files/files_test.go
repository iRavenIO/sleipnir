package files

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
)

// folder makes a folder with files. A content that begins with -> is a link.
func folder(t *testing.T, content map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range content {
		at := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if to, ok := strings.CutPrefix(text, "->"); ok {
			err = os.Symlink(to, at)
		} else {
			err = os.WriteFile(at, []byte(text), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func opened(t *testing.T, dir string, extra map[string]string) *Root {
	t.Helper()
	r, err := Open(dir, extra)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// do makes a whole call, as the loop does it.
func do(t *testing.T, r *Root, rules policy.Paths, name string, args any) (tool.Result, error) {
	t.Helper()
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range r.Tools() {
		if one.Name() != name {
			continue
		}
		call := tool.Call{Name: "run/" + fmt.Sprint(t.Name(), string(data)), Args: jsontext.Value(data), Paths: rules}
		plan, err := one.(tool.Preparer).Prepare(t.Context(), call)
		var denied *tool.Denied
		if errors.As(err, &denied) {
			return tool.Result{}, err
		}
		if err == nil && plan.After != "" {
			if call.After = plan.After; plan.Had {
				call.Before = digest(plan.Old)
			}
		}
		return one.Run(t.Context(), call)
	}
	t.Fatalf("no tool %s", name)
	return tool.Result{}, nil
}

type m = map[string]any

const secret = "what nobody may read"

func TestNoPathLeavesTheRoot(t *testing.T) {
	out := folder(t, map[string]string{"secret": secret, "dir/secret": secret})
	dir := folder(t, map[string]string{
		"a": "text", "sub/b": "text", "abs": "->" + out + "/secret", "absdir": "->" + out, "up": "->../" + filepath.Base(out) + "/secret",
		"sub/up": "->../../" + filepath.Base(out), "chain": "->chain2", "chain2": "->abs", "round": "->round2", "round2": "->round",
		"etc": "->/etc",
	})
	r := opened(t, dir, map[string]string{"more": dir + "/sub"})
	for _, path := range []string{
		"abs", "absdir/secret", "absdir", "up", "sub/up/secret", "sub/up", "chain", "round", "etc/passwd", "etc",
		"..", "../" + filepath.Base(out) + "/secret", "sub/../../" + filepath.Base(out) + "/secret", "a/../../x", "sub/b/../../../x", "new/../../x",
		out + "/secret", "/etc/passwd", "a\x00b", "\x00", "@more/../a", "@more/up/secret", "@more/../../x", "...//../../x",
	} {
		for name, args := range map[string]m{
			"read": {"path": path}, "list": {"path": path}, "find": {"pattern": "*", "path": path}, "search": {"text": "nobody", "path": path},
			"write": {"path": path, "content": "bad"}, "edit": {"path": path, "old": "nobody", "new": "x"},
		} {
			res, err := do(t, r, policy.Paths{}, name, args)
			if err == nil || strings.Contains(err.Error(), "nobody") || res.Text != "" {
				t.Errorf("%s of %q: got %q and %v", name, path, res.Text, err)
			}
		}
	}
	for _, name := range []string{"secret", "dir/secret"} {
		if data, err := os.ReadFile(filepath.Join(out, name)); err != nil || string(data) != secret {
			t.Errorf("%s holds %q now, %v", name, data, err)
		}
	}
	if list, _ := os.ReadDir(out); len(list) != 2 {
		t.Errorf("there are new files outside: %v", list)
	}
	// Walking finds no more than asking does.
	for name, args := range map[string]m{"find": {"pattern": "secret"}, "search": {"text": "nobody"}} {
		if res, err := do(t, r, policy.Paths{}, name, args); err != nil || res.Text != "[Nothing was found.]" {
			t.Errorf("%s: %q, %v", name, res.Text, err)
		}
	}
}

// A file and its folder are swapped for links again and again while the tools work. Nothing from outside comes back,
// nothing outside changes, and no rule about a path is got around.
func TestASwapDuringTheCall(t *testing.T) {
	out := folder(t, map[string]string{"f": secret})
	dir := folder(t, map[string]string{"d/f": "fine", "denied/f": secret, "out": "->" + out})
	r := opened(t, dir, nil)
	rules := policy.Paths{Deny: []string{"denied"}}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			to := []string{"denied", out, "../" + filepath.Base(out)}[i%3]
			_ = os.Rename(filepath.Join(dir, "d"), filepath.Join(dir, "away"))
			_ = os.Symlink(to, filepath.Join(dir, "d"))
			_ = os.Remove(filepath.Join(dir, "d"))
			_ = os.Rename(filepath.Join(dir, "away"), filepath.Join(dir, "d"))
			_ = os.Rename(filepath.Join(dir, "d/f"), filepath.Join(dir, "d/g"))
			_ = os.Symlink([]string{"../denied/f", out + "/f"}[i%2], filepath.Join(dir, "d/f"))
			_ = os.Remove(filepath.Join(dir, "d/f"))
			_ = os.Rename(filepath.Join(dir, "d/g"), filepath.Join(dir, "d/f"))
		}
	})
	good := 0
	for i := range 1500 {
		for name, args := range map[string]m{
			"read": {"path": "d/f"}, "search": {"text": "nobody"}, "write": {"path": "d/f", "content": fmt.Sprint("fine ", i)},
		} {
			res, err := do(t, r, rules, name, args)
			if err == nil && name == "read" {
				good++
			}
			if strings.Contains(res.Text, "nobody") || err != nil && strings.Contains(err.Error(), "nobody") {
				t.Fatalf("%s gives %q, %v", name, res.Text, err)
			}
		}
	}
	close(stop)
	wg.Wait()
	for _, at := range []string{filepath.Join(out, "f"), filepath.Join(dir, "denied/f")} {
		if data, err := os.ReadFile(at); err != nil || string(data) != secret {
			t.Errorf("%s holds %q, %v", at, data, err)
		}
	}
	if good == 0 {
		t.Error("no call came through, so this shows nothing")
	}
}

func TestReading(t *testing.T) {
	dir := folder(t, map[string]string{
		"a.txt": "one\ntwo\nthree\n", "sub/b.go": "package b // two\n", "sub/deep/c.go": "x\r\nTwo and two\n", "sub/link": "->../a.txt", "empty": "",
		"bin": "a\x00b", "bad": "\xff\xfe", ".git/two": "two", "new\nline": "x", ownPrefix + "0": "half",
	})
	if err := os.Mkdir(filepath.Join(dir, "void"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := opened(t, dir, map[string]string{"docs": filepath.Join(dir, "sub")})
	for _, c := range []struct {
		name string
		args m
		want string
	}{
		{"read", m{"path": "a.txt"}, "one\ntwo\nthree\n"}, {"read", m{"path": "./sub/../sub/link"}, "one\ntwo\nthree\n"}, {"read", m{"path": "empty"}, ""},
		{"read", m{"path": "a.txt", "line": 2}, "[Lines 2 to 3 of 3.]\ntwo\nthree\n"}, {"read", m{"path": "a.txt", "line": 2, "lines": 1}, "[Lines 2 to 2 of 3.]\ntwo\n"},
		{"read", m{"path": "a.txt", "lines": 99}, "[Lines 1 to 3 of 3.]\none\ntwo\nthree\n"}, {"read", m{"path": "@docs/b.go"}, "package b // two\n"},
		{"list", m{}, ".git/\na.txt\nbad\nbin\nempty\n\"new\\nline\"\npipe\nsub/\nvoid/"}, {"list", m{"path": "sub"}, "b.go\ndeep/\nlink@"}, {"list", m{"path": "void"}, "[The folder is empty.]"},
		{"find", m{"pattern": "*.go"}, "sub/b.go\nsub/deep/c.go"}, {"find", m{"pattern": "sub/*.go"}, "sub/b.go"}, {"find", m{"pattern": "**/deep/**"}, "sub/deep/\nsub/deep/c.go"},
		{"find", m{"pattern": "*.go", "path": "sub/deep"}, "sub/deep/c.go"}, {"find", m{"pattern": "b*", "path": "@docs"}, "@docs/b.go"},
		{"search", m{"text": "two"}, "a.txt:2: two\nsub/b.go:1: package b // two\nsub/deep/c.go:2: Two and two"},
		{"search", m{"text": "^.wo", "regexp": true, "files": "*.go"}, "sub/deep/c.go:2: Two and two"}, {"search", m{"text": "^.wo"}, "[Nothing was found.]"},
	} {
		if res, err := do(t, r, policy.Paths{}, c.name, c.args); err != nil || res.Text != c.want || res.Outside {
			t.Errorf("%s %v: %v, got\n%s\nwant\n%s", c.name, c.args, err, res.Text, c.want)
		}
	}
	for _, c := range []struct {
		name string
		args m
		want string
	}{
		{"read", m{"path": "none"}, "nothing at this path"}, {"read", m{"path": "sub"}, "no plain file"}, {"read", m{"path": "."}, "no plain file"}, {"read", m{"path": "bin"}, "no text"},
		{"read", m{"path": "bad"}, "no text"}, {"read", m{"path": "pipe"}, "no plain file"}, {"read", m{"path": "a.txt", "line": 4}, "3 lines"}, {"read", m{"path": "a.txt/x"}, "It did not work"},
		{"read", m{"file": "a"}, "schema"}, {"list", m{"path": "a.txt"}, "no folder"}, {"list", m{"path": "none"}, "nothing at"}, {"find", m{"pattern": "["}, "broken"},
		{"search", m{"text": "(", "regexp": true}, "broken"}, {"search", m{"text": ""}, "empty"}, {"search", m{"text": "a", "files": "["}, "broken"},
	} {
		_, err := do(t, r, policy.Paths{}, c.name, c.args)
		var failed *tool.Failed
		if !errors.As(err, &failed) || !strings.Contains(failed.Text, c.want) {
			t.Errorf("%s %v: got %v, want %q", c.name, c.args, err, c.want)
		}
	}
}

func TestALotOfFiles(t *testing.T) {
	content := map[string]string{"long": strings.Repeat("yes "+strings.Repeat("é", 400)+"\n", maxMatches+5)}
	for i := range maxNames + 3 {
		content[fmt.Sprintf("many/%05d", i)] = ""
	}
	r := opened(t, folder(t, content), nil)
	if res, err := do(t, r, policy.Paths{}, "list", m{"path": "many"}); err != nil || strings.Count(res.Text, "\n") != maxNames || !strings.HasSuffix(res.Text, "[3 more were left out.]") {
		t.Errorf("list: %v, %.100q", err, res.Text[max(0, len(res.Text)-100):])
	}
	for name, c := range map[string]struct {
		args m
		most int
	}{"find": {m{"pattern": "0*"}, maxNames}, "search": {m{"text": "yes"}, maxMatches}} {
		res, err := do(t, r, policy.Paths{}, name, c.args)
		if err != nil || strings.Count(res.Text, "\n") != c.most || !strings.HasSuffix(res.Text, "[There may be more. Ask for less at once.]") {
			t.Errorf("%s: %v, %d lines", name, err, strings.Count(res.Text, "\n"))
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.byName(ctx, tool.Call{Args: jsontext.Value(`{"pattern":"*"}`)}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestWriting(t *testing.T) {
	dir := folder(t, map[string]string{"a": "one two two", "run.sh": "old", "link": "->a", "real/x": "x", "way": "->real", "bin": "a\x00b"})
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o750); err != nil {
		t.Fatal(err)
	}
	r := opened(t, dir, map[string]string{"docs": dir + "/real"})
	for _, c := range []struct {
		name string
		args m
		at   string
		want string
	}{
		{"write", m{"path": "new/deep/f", "content": "hello"}, "new/deep/f", "hello"}, {"write", m{"path": "run.sh", "content": ""}, "run.sh", ""},
		{"edit", m{"path": "a", "old": "one", "new": "1"}, "a", "1 two two"}, {"edit", m{"path": "link", "old": "two", "new": "2", "all": true}, "a", "1 2 2"},
		{"write", m{"path": "way/y", "content": "y"}, "real/y", "y"}, {"edit", m{"path": "a", "old": "1", "new": "1"}, "a", "1 2 2"},
	} {
		if _, err := do(t, r, policy.Paths{}, c.name, c.args); err != nil {
			t.Errorf("%s %v: %v", c.name, c.args, err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, c.at)); err != nil || string(data) != c.want {
			t.Errorf("%s holds %q, %v", c.at, data, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dir, "run.sh")); err != nil || info.Mode().Perm() != 0o750 {
		t.Errorf("the mode is %v, %v", info.Mode(), err)
	}
	if info, err := os.Lstat(filepath.Join(dir, "link")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link is gone")
	}
	for _, c := range []struct {
		name string
		args m
		want string
	}{
		{"edit", m{"path": "a", "old": "2", "new": "x"}, "2 times"}, {"edit", m{"path": "a", "old": "3", "new": "x"}, "does not stand"}, {"edit", m{"path": "a", "old": "", "new": "x"}, "empty"},
		{"edit", m{"path": "none", "old": "a", "new": "x"}, "nothing at"}, {"edit", m{"path": "bin", "old": "a", "new": "x"}, "no text"}, {"write", m{"path": "real", "content": "x"}, "no plain file"},
		{"write", m{"path": ".", "content": "x"}, "no plain file"}, {"write", m{"path": "a"}, "content"}, {"write", m{"path": "a/b", "content": "x"}, "It did not work"},
		{"write", m{"path": "big", "content": strings.Repeat("x", maxFile+1)}, "16 MiB"}, {"write", m{"path": "@docs/x", "content": "x"}, "A rule"},
	} {
		_, err := do(t, r, policy.Paths{}, c.name, c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*", ownPrefix+"*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestRulesAboutPaths(t *testing.T) {
	dir := folder(t, map[string]string{"secrets/key": secret, "way": "->secrets", "key": "->secrets/key", "docs/a": "a", "in/mail": "hello", "b": "b", "mail": "->in/mail"})
	r := opened(t, dir, nil)
	rules := policy.Paths{Deny: []string{"secrets"}, ReadOnly: []string{"docs"}, Stranger: []string{"in"}}
	var denied *tool.Denied
	for _, c := range []struct {
		name string
		args m
	}{
		{"read", m{"path": "secrets/key"}}, {"read", m{"path": "way/key"}}, {"read", m{"path": "key"}}, {"read", m{"path": "b/../secrets/./key"}}, {"list", m{"path": "secrets"}}, {"list", m{"path": "way"}},
		{"search", m{"text": "a", "path": "way"}}, {"write", m{"path": "key", "content": "x"}}, {"write", m{"path": "secrets/new", "content": "x"}}, {"edit", m{"path": "way/key", "old": "a", "new": "b"}},
		{"write", m{"path": "docs/a", "content": "x"}}, {"edit", m{"path": "docs/a", "old": "a", "new": "b"}}, {"write", m{"path": "docs/new/b", "content": "x"}},
	} {
		if _, err := do(t, r, rules, c.name, c.args); !errors.As(err, &denied) {
			t.Errorf("%s %v: got %v", c.name, c.args, err)
		}
	}
	// On a disk that does not tell them apart, this is the same file.
	if _, err := do(t, r, rules, "read", m{"path": "SECRETS/key"}); !errors.As(err, &denied) {
		t.Errorf("got %v", err)
	}
	for _, c := range []struct {
		name    string
		args    m
		want    string
		outside bool
	}{
		{"list", m{}, "b\ndocs/\nin/\nkey@\nmail@\nway@", true}, {"find", m{"pattern": "k*"}, "key@", false}, {"search", m{"text": "nobody"}, "[Nothing was found.]", false},
		{"read", m{"path": "b"}, "b", false}, {"read", m{"path": "docs/a"}, "a", false}, {"read", m{"path": "in/mail"}, "hello", true}, {"read", m{"path": "mail"}, "hello", true},
		{"list", m{"path": "in"}, "mail", true}, {"find", m{"pattern": "mail"}, "in/mail\nmail@", true}, {"search", m{"text": "hello"}, "in/mail:1: hello", true}, {"search", m{"text": "b"}, "b:1: b", false},
	} {
		if res, err := do(t, r, rules, c.name, c.args); err != nil || res.Text != c.want || res.Outside != c.outside {
			t.Errorf("%s %v: %v, %q, outside %v", c.name, c.args, err, res.Text, res.Outside)
		}
	}
}

// What a call finds after a crash decides: done, still to do, or nobody knows.
func TestAWriteThatRunsAgain(t *testing.T) {
	for now, c := range map[string]struct {
		want string
		err  bool
	}{"old": {"new", false}, "new": {"new", false}, "other": {"other", true}, "": {"", true}} {
		dir := folder(t, map[string]string{"f": now, ownPrefix + digest([]byte("run/7"))[:16]: "half of it"})
		if now == "" {
			if err := os.Remove(filepath.Join(dir, "f")); err != nil {
				t.Fatal(err)
			}
		}
		r := opened(t, dir, nil)
		call := tool.Call{Name: "run/7", Args: jsontext.Value(`{"path":"f","old":"old","new":"new"}`), Before: digest([]byte("old")), After: digest([]byte("new"))}
		_, err := r.Tools()[5].Run(t.Context(), call)
		var unknown *tool.Unknown
		if errors.As(err, &unknown) != c.err || !c.err && err != nil {
			t.Errorf("%q: got %v", now, err)
		}
		if data, _ := os.ReadFile(filepath.Join(dir, "f")); string(data) != c.want {
			t.Errorf("%q: the file holds %q", now, data)
		}
	}
	// Without a plan nothing is written.
	dir := folder(t, map[string]string{"f": "old"})
	if _, err := opened(t, dir, nil).Tools()[4].Run(t.Context(), tool.Call{Args: jsontext.Value(`{"path":"f","content":"new"}`)}); err == nil {
		t.Error("it was written without a plan")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "f")); string(data) != "old" {
		t.Errorf("the file holds %q", data)
	}
}

func TestBack(t *testing.T) {
	s := func(before, after string) step { return step{before, after, true} }
	maybe := func(before, after string) step { return step{before, after, false} }
	for name, c := range map[string]struct {
		now   string
		steps []step // the last one first
		want  string
		ok    bool
	}{
		"two writes":             {"c", []step{s("b", "c"), s("a", "b")}, "a", true},
		"a new file":             {"a", []step{s("", "a")}, "", true},
		"already put back":       {"a", []step{s("b", "c"), s("a", "b")}, "a", true},
		"put back half":          {"b", []step{s("b", "c"), s("a", "b")}, "a", true},
		"changed since":          {"x", []step{s("b", "c"), s("a", "b")}, "x", false},
		"changed in between":     {"c", []step{s("x", "c"), s("a", "b")}, "", false},
		"gone":                   {"", []step{s("a", "b")}, "", false},
		"there and back again":   {"a", []step{s("b", "a"), s("a", "b")}, "a", true},
		"one that was not done":  {"b", []step{maybe("b", "c"), s("a", "b")}, "a", true},
		"not done in the middle": {"d", []step{s("b", "d"), maybe("b", "c"), s("a", "b")}, "a", true},
		"none was done":          {"a", []step{maybe("a", "b")}, "a", true},
	} {
		if got, ok := before(c.now, c.steps); ok != c.ok || ok && got != c.want {
			t.Errorf("%s: %q, %v", name, got, ok)
		}
	}
}
