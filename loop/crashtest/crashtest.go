// Package crashtest holds a store for tests that dies at a write of one's choice, as a program does that is killed.
package crashtest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/iRavenIO/sleipnir/log"
)

// ErrDead is all that a store gives after its death.
var ErrDead = errors.New("crashtest: the program is dead")

// Disk is what stays when a program dies: a log, its blobs and its inbox, in memory. The zero value is empty.
type Disk struct {
	mu    sync.Mutex
	lines [][]byte
	blobs map[string][]byte
	items map[string][]byte
}

// Cut puts the log back to its first n entries, as a restored copy would.
func (d *Disk) Cut(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lines = d.lines[:n:n]
}

// Open gives a store on the disk. It dies at the write with the number at, counted from 1, or never when at is 0. A
// write is an append, a blob, an item, or an item taken out. The write that kills is lost, or, if kept is set, it is
// done and only its caller does not hear of it.
func (d *Disk) Open(at int, kept bool) *Store { return &Store{d, &fate{at: at, kept: kept}} }

// Also gives a store on another disk in the same program. Their writes are counted together, and both die at once.
func (s *Store) Also(d *Disk) *Store { return &Store{d, s.fate} }

// Store is a log.Store.
type Store struct {
	disk *Disk
	*fate
}

// fate is the life of one program.
type fate struct {
	mu     sync.Mutex
	at     int
	kept   bool
	writes int
}

// Dead says whether the store has died.
func (s *Store) Dead() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dead()
}

func (f *fate) dead() bool { return f.at > 0 && f.writes >= f.at }

func (s *Store) write(do func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	if s.dead() {
		return ErrDead
	}
	s.writes++
	if !s.dead() {
		return do()
	}
	if s.kept {
		_ = do()
	}
	return ErrDead
}

func (s *Store) read(do func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	if s.dead() {
		return ErrDead
	}
	return do()
}

func (d *Disk) chain() (*log.Chain, []log.Entry, error) {
	chain := &log.Chain{}
	var entries []log.Entry
	for _, line := range d.lines {
		e, err := chain.Read(line)
		if err != nil {
			return nil, nil, err
		}
		entries = append(entries, e)
	}
	return chain, entries, nil
}

func (s *Store) Append(_ context.Context, expectSeq uint64, e log.Entry) (log.Entry, error) {
	var kept log.Entry
	err := s.write(func() error {
		chain, _, err := s.disk.chain()
		if err != nil {
			return err
		}
		if chain.Next() != expectSeq {
			return log.ErrConflict
		}
		line, entry, err := chain.Line(e)
		if err != nil {
			return err
		}
		kept = entry
		s.disk.lines = append(s.disk.lines, line)
		return nil
	})
	return kept, err
}

func (s *Store) Read(_ context.Context, from uint64) ([]log.Entry, error) {
	var out []log.Entry
	err := s.read(func() error {
		_, entries, err := s.disk.chain()
		out = entries[min(uint64(len(entries)), max(from, 1)-1):]
		return err
	})
	return out, err
}

func (s *Store) PutBlob(_ context.Context, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:])
	err := s.write(func() error {
		if s.disk.blobs == nil {
			s.disk.blobs = map[string][]byte{}
		}
		s.disk.blobs[name] = slices.Clone(data)
		return nil
	})
	return name, err
}

func (s *Store) GetBlob(_ context.Context, sum string, offset, length int64) ([]byte, error) {
	var out []byte
	err := s.read(func() error {
		data, ok := s.disk.blobs[sum]
		if !ok {
			return log.ErrNotFound
		}
		data = data[min(max(offset, 0), int64(len(data))):]
		if length >= 0 {
			data = data[:min(length, int64(len(data)))]
		}
		out = slices.Clone(data)
		return nil
	})
	return out, err
}

func (s *Store) PutItem(_ context.Context, id string, data []byte) error {
	return s.write(func() error {
		if old, ok := s.disk.items[id]; ok && string(old) != string(data) {
			return log.ErrConflict
		}
		if s.disk.items == nil {
			s.disk.items = map[string][]byte{}
		}
		s.disk.items[id] = slices.Clone(data)
		return nil
	})
}

func (s *Store) Items(context.Context) ([]log.Item, error) {
	var out []log.Item
	err := s.read(func() error {
		for id, data := range s.disk.items {
			out = append(out, log.Item{ID: id, Data: slices.Clone(data)})
		}
		return nil
	})
	slices.SortFunc(out, func(a, b log.Item) int { return strings.Compare(a.ID, b.ID) })
	return out, err
}

func (s *Store) DoneItem(_ context.Context, id string) error {
	return s.write(func() error {
		delete(s.disk.items, id)
		return nil
	})
}
