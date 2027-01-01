package runs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/log/objstore"
)

// bucket is an object store in memory. It lists two objects at a time.
type bucket struct {
	mu  sync.Mutex
	all map[string][]byte
}

func (b *bucket) PutIfAbsent(ctx context.Context, key string, r io.Reader, size int64) (bool, error) {
	b.mu.Lock()
	_, there := b.all[key]
	b.mu.Unlock()
	if there {
		return false, nil
	}
	return true, b.Put(ctx, key, r, size)
}

func (b *bucket) Put(_ context.Context, key string, r io.Reader, _ int64) error {
	data, err := io.ReadAll(r)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.all[key] = data
	return err
}

func (b *bucket) Get(_ context.Context, key string) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, there := b.all[key]
	if !there {
		return nil, errs.New("not_found")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (b *bucket) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.all, key)
	return nil
}

func (b *bucket) List(_ context.Context, prefix, after string) (out []blob.Object, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, key := range slices.Sorted(maps.Keys(b.all)) {
		if strings.HasPrefix(key, prefix) && key > after && len(out) < 2 {
			out = append(out, blob.Object{Key: key})
		}
	}
	return out, nil
}

// keyService binds a value to its key and its place, as the real one does.
type keyService struct{}

func (keyService) Seal(_ context.Context, key string, plain []byte, aad string) (string, error) {
	return key + "|" + aad + "|" + string(plain), nil
}

func (keyService) Open(_ context.Context, key, sealed, aad string) ([]byte, error) {
	plain, ok := strings.CutPrefix(sealed, key+"|"+aad+"|")
	if !ok {
		return nil, errors.New("sealed for another place")
	}
	return []byte(plain), nil
}

func newLogs() (*Logs, *bucket) {
	b := &bucket{all: map[string][]byte{}}
	return &Logs{Objects: func(context.Context) (objstore.Objects, error) { return b, nil }, Keys: keyService{}, Tenant: "tnt"}, b
}

// begin makes a run with one blob.
func begin(t *testing.T, l *Logs, text string) (run, key, sum string) {
	t.Helper()
	run = log.NewRunID()
	key, err := l.NewKey(t.Context(), run)
	if err != nil {
		t.Fatal(err)
	}
	store, err := l.Open(t.Context(), run, key)
	if err != nil {
		t.Fatal(err)
	}
	if sum, err = store.PutBlob(t.Context(), []byte(text)); err != nil {
		t.Fatal(err)
	}
	return run, key, sum
}

func TestLogs_AreReadWithTheirOwnKeyOnly(t *testing.T) {
	l, b := newLogs()
	first, key, sum := begin(t, l, "a private word")
	second, other, _ := begin(t, l, "a private word")
	for name, data := range b.all {
		if bytes.Contains(data, []byte("private")) {
			t.Errorf("%s holds the text in clear", name)
		}
	}
	store, err := l.Open(t.Context(), first, key)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetBlob(t.Context(), sum, 0, -1); err != nil || string(got) != "a private word" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := l.Open(t.Context(), first, other); err == nil {
		t.Error("the key of another run was taken")
	}
	// Somebody who can write to the store puts an object of one run into the place of another one's.
	place := func(run string) string { return run + "/runs/" + run + "/blobs/" + sum }
	if b.all[place(first)] == nil {
		t.Fatalf("there is no %s", place(first))
	}
	b.all[place(first)] = b.all[place(second)]
	if _, err := store.GetBlob(t.Context(), sum, 0, -1); !errors.Is(err, objstore.ErrSeal) {
		t.Errorf("a strange object gave %v", err)
	}
}

func TestRemove_LeavesNothingOfTheRunAndItsSubagents(t *testing.T) {
	l, b := newLogs()
	gone, _, _ := begin(t, l, "one")
	stays, _, _ := begin(t, l, "two")
	for _, name := range []string{"a", "b", "c"} { // more than one page
		b.all[gone+"/runs/"+log.ChildRunID(gone, 7)+"/log/"+name] = []byte("x")
	}
	for range 2 {
		if err := l.Remove(t.Context(), gone); err != nil {
			t.Fatal(err)
		}
	}
	b.all[gone+"/"] = nil // the folder alone, which is no object
	if err := l.Remove(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	delete(b.all, gone+"/")
	for name := range b.all {
		if !strings.HasPrefix(name, stays+"/") {
			t.Errorf("%s is left", name)
		}
	}
	if len(b.all) == 0 {
		t.Error("the other run is gone too")
	}
}
