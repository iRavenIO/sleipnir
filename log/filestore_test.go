package log

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const childDir = "SLEIPNIR_LOG_TEST_DIR"

func TestMain(m *testing.M) {
	if dir := os.Getenv(childDir); dir != "" {
		os.Exit(appendInChild(dir))
	}
	os.Exit(m.Run())
}

func json2(v any) (string, error) {
	data, err := json.Marshal(v)
	return string(data), err
}

func sumOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func create(t *testing.T, dir string) *FileStore {
	t.Helper()
	s, err := CreateFile(t.Context(), dir, testRun)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	mustAppend(t, s, 1, testStart(testRun))
	return s
}

func open(t *testing.T, dir string) *FileStore {
	t.Helper()
	s, err := OpenFile(t.Context(), dir, testRun)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mustAppend(t *testing.T, s *FileStore, seq uint64, b Body) {
	t.Helper()
	e, err := s.Append(t.Context(), seq, NewEntry(testTime, b))
	if err != nil {
		t.Fatal(err)
	}
	if e.Seq != seq {
		t.Fatalf("entry %d got the number %d", seq, e.Seq)
	}
}

func contents(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, testRun+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func addBytes(t *testing.T, dir, data string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, testRun+".jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestWrongNumberIsAConflict(t *testing.T) {
	dir := t.TempDir()
	s := create(t, dir)
	before := contents(t, dir)
	for _, seq := range []uint64{0, 1, 3, math.MaxUint64} {
		if _, err := s.Append(t.Context(), seq, NewEntry(testTime, &User{Text: "x"})); !errors.Is(err, ErrConflict) {
			t.Errorf("number %d gave %v", seq, err)
		}
	}
	if contents(t, dir) != before {
		t.Error("a refused append wrote something")
	}
	mustAppend(t, s, 2, &User{Text: "x"})
}

func TestTheSecondHolderIsRefused(t *testing.T) {
	dir := t.TempDir()
	a := create(t, dir)
	b := open(t, dir)
	mustAppend(t, b, 2, &User{Text: "b"})
	if _, err := a.Append(t.Context(), 2, NewEntry(testTime, &User{Text: "a"})); !errors.Is(err, ErrConflict) {
		t.Errorf("the first holder got %v", err)
	}
	entries, err := a.Read(t.Context(), 2)
	if err != nil || len(entries) != 1 || entries[0].Body.(*User).Text != "b" {
		t.Errorf("the log holds %v, %v", entries, err)
	}
}

// appendInChild is what the other processes of TestTwoProcesses do.
func appendInChild(dir string) int {
	ctx := context.Background()
	s, err := OpenFile(ctx, dir, testRun)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	next := s.Next()
	fmt.Println("ready")
	io.Copy(io.Discard, os.Stdin) // The parent closes it for all children at once.
	_, err = s.Append(ctx, next, NewEntry(testTime, &User{Text: fmt.Sprint(os.Getpid())}))
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ErrConflict):
		return 3
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}

func TestTwoProcesses(t *testing.T) {
	dir := t.TempDir()
	s := create(t, dir)
	for round := range 5 {
		var children []*exec.Cmd
		var starts []io.Closer
		for range 2 {
			c := exec.CommandContext(t.Context(), os.Args[0])
			c.Env = append(os.Environ(), childDir+"="+dir)
			c.Stderr = os.Stderr
			in, err := c.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			if word, err := bufio.NewReader(out).ReadString('\n'); word != "ready\n" {
				t.Fatalf("the child says %q, %v", word, err)
			}
			children, starts = append(children, c), append(starts, in)
		}
		for _, in := range starts {
			in.Close()
		}
		codes := map[int]int{}
		for _, c := range children {
			c.Wait()
			codes[c.ProcessState.ExitCode()]++
		}
		if codes[0] != 1 || codes[3] != 1 {
			t.Fatalf("round %d: exit codes %v, want one winner (0) and one conflict (3)", round, codes)
		}
	}
	entries, err := s.Read(t.Context(), 1)
	if err != nil || len(entries) != 6 {
		t.Fatalf("%d entries, %v", len(entries), err)
	}
}

func TestTornEndIsCut(t *testing.T) {
	line := strings.TrimSuffix(strings.SplitAfter(string(makeLog(t, testStart(testRun), &User{Text: "x"})), "\n")[1], "\n")
	for name, torn := range map[string]string{"a part": line[:30], "one byte": "{", "a whole entry without its newline": line} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a := create(t, dir)
			before := contents(t, dir)
			addBytes(t, dir, torn)
			b := open(t, dir)
			if contents(t, dir) != before {
				t.Error("the end was not cut")
			}
			mustAppend(t, b, 2, &User{Text: "x"})

			// A holder that was open all the time cuts what another process left when it died.
			addBytes(t, dir, torn)
			mustAppend(t, a, 3, &User{Text: "y"})
			if entries, err := open(t, dir).Read(t.Context(), 0); err != nil || len(entries) != 3 {
				t.Errorf("%d entries, %v", len(entries), err)
			}
		})
	}
}

func TestOpenRefusesABadLog(t *testing.T) {
	for name, change := range map[string]func(string) string{
		"a broken whole line": func(s string) string { return s + "{\"v\":1\n" },
		"a gap":               func(s string) string { l := strings.SplitAfter(s, "\n"); return l[0] + l[2] },
		"a broken chain":      func(s string) string { return strings.Replace(s, "hello", "jello", 1) },
		"another run": func(s string) string {
			return strings.Replace(strings.SplitAfter(s, "\n")[0], testRun, testRun[:len(testRun)-1]+"Z", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := create(t, dir)
			mustAppend(t, s, 2, &User{Text: "hello"})
			mustAppend(t, s, 3, &ModelStart{Call: 1})
			bad := change(contents(t, dir))
			// The torn end shows that a refused log is not touched, not even there.
			bad += "{torn"
			if err := os.WriteFile(filepath.Join(dir, testRun+".jsonl"), []byte(bad), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := OpenFile(t.Context(), dir, testRun)
			if _, ok := errors.AsType[*LineError](err); !ok {
				t.Errorf("got %v, want a refusal with its line", err)
			}
			if contents(t, dir) != bad {
				t.Error("a refused log was changed")
			}
		})
	}
}

func TestAChangeUnderALivingHolderIsSeen(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, path, data string){
		"the last line is another": func(t *testing.T, path, data string) {
			os.WriteFile(path, []byte(strings.Replace(data, "hello", "jello", 1)), 0o600)
		},
		"the log is shorter": func(t *testing.T, path, data string) { os.Truncate(path, 5) },
		"another file stands there": func(t *testing.T, path, data string) {
			os.WriteFile(path+".x", []byte(data), 0o600)
			os.Rename(path+".x", path)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := create(t, dir)
			mustAppend(t, s, 2, &User{Text: "hello"})
			change(t, filepath.Join(dir, testRun+".jsonl"), contents(t, dir))
			if _, err := s.Read(t.Context(), 1); !errors.Is(err, errChanged) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestCreateAndOpen(t *testing.T) {
	dir := t.TempDir()
	if _, err := OpenFile(t.Context(), dir, testRun); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a run that is not there gave %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("opening nothing left %v", left)
	}
	dir = filepath.Join(dir, "not", "there")
	create(t, dir)
	if _, err := CreateFile(t.Context(), dir, testRun); !errors.Is(err, fs.ErrExist) {
		t.Errorf("a second create gave %v", err)
	}
	if _, err := CreateFile(t.Context(), dir, "../x"); err == nil {
		t.Error("a path was taken as an id")
	}
}

func TestAfterAFailedWriteTheStoreStops(t *testing.T) {
	dir := t.TempDir()
	s := create(t, dir)
	whole := s.file
	readOnly, err := os.Open(whole.Name())
	if err != nil {
		t.Fatal(err)
	}
	s.file = readOnly
	if _, err := s.Append(t.Context(), 2, NewEntry(testTime, &User{Text: "x"})); !errors.Is(err, ErrBroken) {
		t.Errorf("the failed write gave %v", err)
	}
	s.file = whole
	readOnly.Close()
	if _, err := s.Append(t.Context(), 2, NewEntry(testTime, &User{Text: "x"})); !errors.Is(err, ErrBroken) {
		t.Errorf("the next append gave %v", err)
	}
	if _, err := s.Read(t.Context(), 1); !errors.Is(err, ErrBroken) {
		t.Errorf("a read gave %v", err)
	}
	mustAppend(t, open(t, dir), 2, &User{Text: "x"})
}

func TestAppendGivesUpWithItsContext(t *testing.T) {
	dir := t.TempDir()
	a, b := create(t, dir), open(t, dir)
	if got, err := tryLock(b.lock); !got || err != nil {
		t.Fatal(got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := contents(t, dir)
	if _, err := a.Append(ctx, 2, NewEntry(testTime, &User{Text: "x"})); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if contents(t, dir) != before {
		t.Error("something was written without the lock")
	}
	unlockFile(b.lock)
	mustAppend(t, a, 2, &User{Text: "x"})
}

func TestBlobs(t *testing.T) {
	dir := t.TempDir()
	s := create(t, dir)
	sum, err := s.PutBlob(t.Context(), []byte("0123456789"))
	if err != nil || sum != sumOf("0123456789") {
		t.Fatal(sum, err)
	}
	if again, err := s.PutBlob(t.Context(), []byte("0123456789")); err != nil || again != sum {
		t.Fatal(again, err)
	}
	for _, c := range []struct {
		offset, length int64
		want           string
	}{{0, -1, "0123456789"}, {2, 3, "234"}, {8, 9, "89"}, {10, 1, ""}, {99, 5, ""}, {0, 0, ""}, {3, math.MaxInt64, "3456789"}, {math.MaxInt64, math.MaxInt64, ""}} {
		if got, err := s.GetBlob(t.Context(), sum, c.offset, c.length); err != nil || string(got) != c.want {
			t.Errorf("%d, %d: %q, %v", c.offset, c.length, got, err)
		}
	}
	if _, err := s.GetBlob(t.Context(), sum, -1, 1); err == nil {
		t.Error("an offset under 0 was taken")
	}
	if _, err := s.GetBlob(t.Context(), testDigest, 0, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing blob gave %v", err)
	}
	if _, err := s.GetBlob(t.Context(), "../"+testRun+".jsonl", 0, 1); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a path gave %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blobs", sum), []byte("0123456780"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetBlob(t.Context(), sum, 0, 2); !errors.Is(err, ErrDamaged) || got != nil {
		t.Errorf("a changed blob gave %q, %v", got, err)
	}
	if _, err := s.PutBlob(t.Context(), []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetBlob(t.Context(), sum, 0, 2); err != nil {
		t.Errorf("a blob that was put again gave %v", err)
	}
}

func TestInbox(t *testing.T) {
	dir := t.TempDir()
	s := create(t, dir)
	first, second := NewItemID(), NewItemID()
	for _, id := range []string{second, first, first} {
		if err := s.PutItem(t.Context(), id, []byte(id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutItem(t.Context(), first, []byte("another")); !errors.Is(err, ErrConflict) {
		t.Errorf("another item under the same id gave %v", err)
	}
	if err := s.PutItem(t.Context(), "sli_../x", nil); err == nil {
		t.Error("a path was taken as an id")
	}
	if err := s.PutItem(t.Context(), NewItemID(), make([]byte, MaxItem+1)); err == nil {
		t.Error("an item over the bound was taken")
	}
	items, err := s.Items(t.Context())
	if err != nil || len(items) != 2 || items[0].ID != first || items[1].ID != second || string(items[0].Data) != first {
		t.Fatalf("%v, %v", items, err)
	}
	for range 2 {
		if err := s.DoneItem(t.Context(), first); err != nil {
			t.Fatal(err)
		}
	}
	if items, err = s.Items(t.Context()); err != nil || len(items) != 1 {
		t.Fatalf("%v, %v", items, err)
	}

	other, err := CreateFile(t.Context(), dir, NewRunID())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if items, err := other.Items(t.Context()); err != nil || len(items) != 0 {
		t.Errorf("another run sees %v, %v", items, err)
	}
}

func TestTheLargestItemFitsIntoALine(t *testing.T) {
	s := create(t, t.TempDir())
	mustAppend(t, s, 2, &User{Item: testItem, Text: string(bytes.Repeat([]byte{1}, MaxItem))})
}
