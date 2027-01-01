package loop

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/door/fake"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool/files"
)

// inFolder is a world whose tools work in a folder with one file, f, that holds "0".
func inFolder(t *testing.T, script []fake.Step) (*world, *files.Root, string) {
	t.Helper()
	dir := t.TempDir()
	put(t, dir, "f", "0")
	root := must[*files.Root](t)(files.Open(dir, nil))
	t.Cleanup(func() { _ = root.Close() })
	return newWorld(t, script, root.Tools()...), root, dir
}

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func holdsText(t *testing.T, dir, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if got := string(data); err != nil && !os.IsNotExist(err) || got != want {
		t.Errorf("%s holds %q, %v, want %q", name, got, err, want)
	}
}

func writes(n int) []fake.Step {
	var steps []fake.Step
	for i := 1; i <= n; i++ {
		steps = append(steps, say(log.StopTools, use("a", "edit", fmt.Sprintf(`{"path":"f","old":"%d","new":"%d"}`, i-1, i)),
			use("b", "write", fmt.Sprintf(`{"path":"new/%d","content":"%d"}`, i, i))))
	}
	return append(steps, done)
}

func TestUndoAfterTenWrites(t *testing.T) {
	w, root, dir := inFolder(t, writes(5))
	w.run(CauseDone)
	holdsText(t, dir, "f", "5")
	holdsText(t, dir, "new/5", "5")
	undo := func(left int) {
		t.Helper()
		list := must[[]files.Undone](t)(root.Undo(t.Context(), w.entries(), w.disk.Open(0, false)))
		n := 0
		for _, u := range list {
			if u.Err != nil {
				n++
			}
		}
		if len(list) != 6 || n != left {
			t.Errorf("got %v", list)
		}
	}
	undo(0)
	undo(0) // the second time there is nothing to do
	holdsText(t, dir, "f", "0")
	for i := range 5 {
		if _, err := os.Stat(filepath.Join(dir, "new", fmt.Sprint(i+1))); !os.IsNotExist(err) {
			t.Errorf("new/%d is still there: %v", i+1, err)
		}
	}
	put(t, dir, "f", "mine")
	undo(1)
	holdsText(t, dir, "f", "mine")
}

// Whatever write kills the program, each change is made once, and the files can be put back.
func TestACrashWhileFilesAreWritten(t *testing.T) {
	for _, kept := range []bool{false, true} {
		for k, died := 1, true; died; k++ {
			w, root, dir := inFolder(t, writes(2))
			died = w.live(k, kept)
			w.live(0, false)
			holdsText(t, dir, "f", "2")
			holdsText(t, dir, "new/1", "1")
			holdsText(t, dir, "new/2", "2")
			if slices.ContainsFunc(w.outcomes(), func(o log.Outcome) bool { return o != log.OutcomeOK }) {
				t.Errorf("write %d: %v", k, neutral(w.entries()))
			}
			for _, u := range must[[]files.Undone](t)(root.Undo(t.Context(), w.entries(), w.disk.Open(0, false))) {
				if u.Err != nil {
					t.Errorf("write %d: %s: %v", k, u.Path, u.Err)
				}
			}
			holdsText(t, dir, "f", "0")
			holdsText(t, dir, "new/2", "")
		}
	}
}

func TestRulesAboutFiles(t *testing.T) {
	w, _, dir := inFolder(t, []fake.Step{
		say(log.StopTools, use("a", "write", `{"path":"keys/a","content":"x"}`), use("b", "read", `{"path":"keys/a"}`), use("c", "edit", `{"path":"f","old":"7","new":"8"}`)), done,
	})
	w.policy.Paths.Deny = []string{"keys"}
	w.policy.Tools.Allow = []string{"edit"}
	w.asker = nil
	w.run(CauseDone) // nobody is asked about what is denied anyway, or the run would wait
	if got := w.outcomes(); !slices.Equal(got, []log.Outcome{log.OutcomeDenied, log.OutcomeDenied, log.OutcomeError}) {
		t.Errorf("got %v", neutral(w.entries()))
	}
	if _, err := os.Stat(filepath.Join(dir, "keys")); !os.IsNotExist(err) {
		t.Error("a folder was made")
	}
}

func TestFilesOfAStranger(t *testing.T) {
	script := []fake.Step{say(log.StopTools, use("a", "read", `{"path":"f"}`)), done}
	marks := func(w *world) (at []uint64) {
		for _, e := range w.entries() {
			if e.Body.Kind() == log.KindMark {
				at = append(at, e.Seq)
			}
		}
		return at
	}
	for pattern, want := range map[string]int{"g": 0, "f": 1, "**": 1} {
		for k, died := 1, true; died; k++ {
			w, _, _ := inFolder(t, script)
			w.policy.Paths.Stranger = []string{pattern}
			died = w.live(k, false)
			w.live(0, false)
			at := marks(w)
			if len(at) != want {
				t.Fatalf("%s, write %d: marks at %v", pattern, k, at)
			}
			if pattern == "**" && !died && at[0] != 2 {
				t.Errorf("the mark is entry %d", at[0])
			}
			for _, e := range w.entries() {
				if end, ok := e.Body.(*log.ToolEnd); ok && want == 1 && end.Outcome == log.OutcomeOK && e.Seq < at[0] {
					t.Errorf("%s, write %d: the text stands in the log before the mark", pattern, k)
				}
			}
		}
	}
}

func TestTheKeptListNamesWrittenFiles(t *testing.T) {
	bodies := []log.Body{&log.User{Text: "Go."}}
	for i := range 205 {
		at := uint64(len(bodies) + 2)
		path, outcome := fmt.Sprintf("dir/%03d", i), log.OutcomeOK
		switch i {
		case 1:
			path = "dir/204" // written again at the end
		case 203:
			path, outcome = "not written", log.OutcomeError
		}
		start := &log.ToolStart{For: log.CallRef{Answer: at}, Tool: "write", Call: "a", Effect: log.EffectRepeat, ArgsSHA256: digest(nil), After: digest(nil)}
		bodies = append(bodies, answer(log.StopTools, use("a", "write", fmt.Sprintf(`{"path":%q,"content":"x"}`, path))), start, &log.ToolEnd{Start: at + 1, Outcome: outcome})
	}
	list := listOf(t, 0, bodies...)
	_, list, _ = strings.Cut(list, "## Files that this run has written\n")
	list, _, _ = strings.Cut(list, "\n\n")
	if n := strings.Count(list, "\n- "); n != maxWritten || !strings.HasSuffix(list, `- "dir/204"`) || strings.Count(list, "dir/204") != 1 || strings.Contains(list, "not written") || strings.Contains(list, "dir/000") {
		t.Errorf("%d paths\n%.300s", n, list)
	}
}
