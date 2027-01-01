// Package logtest holds the tests that every store of a log has to pass.
package logtest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/sleipnir/log"
)

// Holder opens the log of a run once more, as another process does.
type Holder func(t *testing.T, run string) log.Store

var at = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

// Start is the first entry of a run.
func Start(run string) *log.Start {
	digest := strings.Repeat("0a", 32)
	return &log.Start{
		Run: run, Program: "0.0.0", Fmt: 1, Model: "small", Door: "anthropic_messages",
		Limits:  log.Limits{Turns: 50, Minutes: 30, ModelCalls: 300},
		System1: digest, System2: []string{}, Tools: []log.ToolRef{}, Policies: []string{},
	}
}

func add(t *testing.T, s log.Store, seq uint64, b log.Body) {
	t.Helper()
	if e, err := s.Append(t.Context(), seq, log.NewEntry(at, b)); err != nil || e.Seq != seq {
		t.Fatalf("entry %d: number %d, %v", seq, e.Seq, err)
	}
}

func user(text string) *log.User { return &log.User{Text: text} }

// Test runs all of them.
func Test(t *testing.T, open Holder) {
	begin := func(t *testing.T) (string, log.Store) {
		run := log.NewRunID()
		s := open(t, run)
		add(t, s, 1, Start(run))
		return run, s
	}

	t.Run("a wrong number is a conflict", func(t *testing.T) {
		_, s := begin(t)
		for _, seq := range []uint64{0, 1, 3, math.MaxUint64} {
			if _, err := s.Append(t.Context(), seq, log.NewEntry(at, user("x"))); !errors.Is(err, log.ErrConflict) {
				t.Errorf("number %d gave %v", seq, err)
			}
		}
		if entries, err := s.Read(t.Context(), 1); err != nil || len(entries) != 1 {
			t.Errorf("a refused append wrote something: %d entries, %v", len(entries), err)
		}
		add(t, s, 2, user("x"))
	})

	t.Run("the second holder is refused", func(t *testing.T) {
		run, a := begin(t)
		b := open(t, run)
		add(t, b, 2, user("b"))
		if _, err := a.Append(t.Context(), 2, log.NewEntry(at, user("a"))); !errors.Is(err, log.ErrConflict) {
			t.Errorf("the first holder got %v", err)
		}
		entries, err := a.Read(t.Context(), 2)
		if err != nil || len(entries) != 1 || entries[0].Body.(*log.User).Text != "b" {
			t.Errorf("the log holds %v, %v", entries, err)
		}
		add(t, a, 3, user("a"))
	})

	t.Run("of 50 writers of one number one wins", func(t *testing.T) {
		const writers = 50
		run, s := begin(t)
		var stores []log.Store
		for range writers {
			stores = append(stores, open(t, run))
		}
		won := make([]error, writers)
		var wg sync.WaitGroup
		for i, w := range stores {
			// All of them write the same bytes, so only the store can tell them apart.
			wg.Go(func() { _, won[i] = w.Append(t.Context(), 2, log.NewEntry(at, user("the same"))) })
		}
		wg.Wait()
		winners := 0
		for i, err := range won {
			switch {
			case err == nil:
				winners++
			case !errors.Is(err, log.ErrConflict):
				t.Errorf("writer %d: %v", i, err)
			}
		}
		if entries, err := s.Read(t.Context(), 1); winners != 1 || err != nil || len(entries) != 2 {
			t.Errorf("%d won, %d entries, %v", winners, len(entries), err)
		}
	})

	t.Run("a log with calls inside another one is read again", func(t *testing.T) {
		run, s := begin(t)
		sum := sha256.Sum256([]byte("{}"))
		digest := hex.EncodeToString(sum[:])
		add(t, s, 2, &log.ToolStart{For: log.CallRef{Answer: 1}, Tool: "script", Call: "a", Effect: log.EffectOuter, ArgsSHA256: digest})
		for i, b := range []log.Body{
			&log.ToolStart{For: log.CallRef{Answer: 1, In: 2, Nth: 1}, Tool: "send", Effect: log.EffectOnce, ArgsSHA256: digest, Args: "{}"},
			&log.ToolEnd{Start: 3, Outcome: log.OutcomeOK}, &log.ToolEnd{Start: 2, Outcome: log.OutcomeOK}, user("x"),
		} {
			for _, holder := range []log.Store{s, open(t, run)} {
				if entries, err := holder.Read(t.Context(), 1); err != nil || len(entries) != i+2 {
					t.Fatalf("%d entries, %v", len(entries), err)
				}
			}
			add(t, s, uint64(i+3), b)
		}
	})

	t.Run("a log is read again", func(t *testing.T) {
		run, s := begin(t)
		for seq := uint64(2); seq <= 20; seq++ {
			add(t, s, seq, user(strings.Repeat("x", int(seq))))
		}
		entries, err := open(t, run).Read(t.Context(), 18)
		if err != nil || len(entries) != 3 || entries[0].Seq != 18 || len(entries[2].Body.(*log.User).Text) != 20 {
			t.Errorf("got %v, %v", entries, err)
		}
		if entries, err := s.Read(t.Context(), 21); err != nil || len(entries) != 0 {
			t.Errorf("behind the end: %v, %v", entries, err)
		}
	})

	t.Run("a log of another run is refused", func(t *testing.T) {
		s := open(t, log.NewRunID())
		if _, err := s.Append(t.Context(), 1, log.NewEntry(at, Start(log.NewRunID()))); err == nil {
			t.Error("it was taken")
		}
	})

	t.Run("blobs", func(t *testing.T) {
		_, s := begin(t)
		data := []byte("0123456789")
		digest := sha256.Sum256(data)
		var sum string
		for range 2 {
			var err error
			if sum, err = s.PutBlob(t.Context(), data); err != nil || sum != hex.EncodeToString(digest[:]) {
				t.Fatal(sum, err)
			}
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
		if _, err := s.GetBlob(t.Context(), strings.Repeat("0b", 32), 0, 1); !errors.Is(err, log.ErrNotFound) {
			t.Errorf("a missing blob gave %v", err)
		}
		if _, err := s.GetBlob(t.Context(), "../log/000000000001", 0, 1); err == nil || errors.Is(err, log.ErrNotFound) {
			t.Errorf("a path gave %v", err)
		}
		empty, err := s.PutBlob(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetBlob(t.Context(), empty, 0, -1); err != nil || len(got) != 0 {
			t.Errorf("an empty blob gave %q, %v", got, err)
		}
	})

	t.Run("the inbox", func(t *testing.T) {
		run, s := begin(t)
		first, second := log.NewItemID(), log.NewItemID()
		for _, id := range []string{second, first, first} {
			if err := s.PutItem(t.Context(), id, []byte(id)); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.PutItem(t.Context(), first, []byte("another")); !errors.Is(err, log.ErrConflict) {
			t.Errorf("another item under the same id gave %v", err)
		}
		if err := s.PutItem(t.Context(), "sli_../x", nil); err == nil {
			t.Error("a path was taken as an id")
		}
		if err := s.PutItem(t.Context(), log.NewItemID(), make([]byte, log.MaxItem+1)); err == nil {
			t.Error("an item over the bound was taken")
		}
		items, err := open(t, run).Items(t.Context())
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
		_, other := begin(t)
		if items, err := other.Items(t.Context()); err != nil || len(items) != 0 {
			t.Errorf("another run sees %v, %v", items, err)
		}
	})

	t.Run("the largest item", func(t *testing.T) {
		_, s := begin(t)
		add(t, s, 2, &log.User{Item: log.NewItemID(), Text: string(bytes.Repeat([]byte{1}, log.MaxItem))})
		if entries, err := s.Read(t.Context(), 2); err != nil || len(entries) != 1 || len(entries[0].Body.(*log.User).Text) != log.MaxItem {
			t.Errorf("%d entries, %v", len(entries), err)
		}
	})
}
