// Package objstore keeps the log of a run in an object store, for a service that has no disk of its own.
package objstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/sleipnir/log"
)

// Objects is what this package needs of an object store. *blob.Store is one.
type Objects interface {
	// PutIfAbsent says whether it has written. Of several writers of one key exactly one may hear yes. Prove checks that.
	PutIfAbsent(ctx context.Context, key string, r io.Reader, size int64) (bool, error)
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	// List gives at most 1,000 objects in the order of their keys, from the first one behind after.
	List(ctx context.Context, prefix, after string) ([]blob.Object, error)
}

var _ Objects = (*blob.Store)(nil)

// ErrSeal is what Open gives when the bytes were changed or sealed for another key.
var ErrSeal = errors.New("the seal of this object is broken")

// Seal closes the bytes of an object, and Open opens them. Both get the key of the object, and Open must give ErrSeal if
// the bytes were sealed for another key. Else whoever can write to the store could put one object in the place of
// another. With any other error Open says that it could not look, as when the service with the keys is away.
type (
	Seal func(ctx context.Context, key string, data []byte) ([]byte, error)
	Open func(ctx context.Context, key string, sealed []byte) ([]byte, error)
)

// Config is what all runs of a store share.
type Config struct {
	Objects Objects
	// Prefix stands before every key. It is empty or ends with a slash.
	Prefix string
	Seal   Seal
	Open   Open
}

func (c Config) check() error {
	switch {
	case c.Objects == nil || c.Seal == nil || c.Open == nil:
		return errors.New("objstore: the store, Seal and Open must be set")
	case c.Prefix != "" && !strings.HasSuffix(c.Prefix, "/"):
		return errors.New("objstore: the prefix does not end with a slash")
	}
	return nil
}

func (c Config) folder(run string) string { return c.Prefix + "runs/" + run + "/" }

// Store keeps one run in objects:
//
//	<prefix>runs/<run>/log/<number of the entry as 12 digits>
//	<prefix>runs/<run>/blobs/<sha256>
//	<prefix>runs/<run>/inbox/<id>
//
// Several processes can open the same run. Of those that append the same number one wins, and the others get
// log.ErrConflict.
type Store struct {
	cfg    Config
	run    string
	folder string

	mu     sync.Mutex
	chain  log.Chain
	broken error
}

var _ log.Store = (*Store)(nil)

// New opens the log of a run and reads it whole. A run without an entry has an empty log.
func New(ctx context.Context, cfg Config, run string) (*Store, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	if err := log.CheckRunID(run); err != nil {
		return nil, err
	}
	s := &Store{cfg: cfg, run: run, folder: cfg.folder(run)}
	if err := s.catchUp(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// maxSeq is the highest number that fits into the 12 digits of a key.
const maxSeq = 999_999_999_999

func (s *Store) entryKey(seq uint64) string { return fmt.Sprintf("%slog/%012d", s.folder, seq) }

func (s *Store) Append(ctx context.Context, expectSeq uint64, e log.Entry) (log.Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		return log.Entry{}, s.broken
	}
	if expectSeq != s.chain.Next() {
		if err := s.catchUp(ctx); err != nil {
			return log.Entry{}, err
		}
	}
	if next := s.chain.Next(); expectSeq != next || expectSeq > maxSeq {
		return log.Entry{}, fmt.Errorf("entry %d expected, the next is %d: %w", expectSeq, next, log.ErrConflict)
	}
	line, kept, err := s.chain.Line(e)
	if err != nil {
		return log.Entry{}, fmt.Errorf("this entry cannot be written: %w", err)
	}
	if err := s.checkRun(kept); err != nil {
		return log.Entry{}, err
	}
	key := s.entryKey(expectSeq)
	object, err := s.seal(ctx, key, line, maxEntry)
	if err != nil {
		return log.Entry{}, err
	}
	won, err := s.cfg.Objects.PutIfAbsent(ctx, key, bytes.NewReader(object), int64(len(object)))
	if err == nil && !won {
		// The answer to a write can be lost and the client write again. Then the entry that is there is this one.
		var there []byte
		if there, _, err = s.get(ctx, key, maxEntry); err == nil {
			won = bytes.Equal(there, object)
		}
	}
	if err != nil {
		// Also when the store says that two writers met, which some do instead of naming a winner.
		s.broken = fmt.Errorf("%w: %w", log.ErrBroken, err)
		return log.Entry{}, s.broken
	}
	if !won {
		return log.Entry{}, fmt.Errorf("entry %d is there: %w", expectSeq, log.ErrConflict)
	}
	if _, err := s.chain.Read(line); err != nil {
		return log.Entry{}, err
	}
	return kept, nil
}

func (s *Store) Read(ctx context.Context, from uint64) ([]log.Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		return nil, s.broken
	}
	var out []log.Entry
	var chain log.Chain
	known := chain.Same(&s.chain)
	err := s.read(ctx, &chain, func(e log.Entry) {
		known = known || chain.Same(&s.chain)
		if e.Seq >= from {
			out = append(out, e)
		}
	})
	if err != nil {
		return nil, err
	}
	if !known {
		return nil, errChanged
	}
	s.chain = chain
	return out, nil
}

var errChanged = errors.New("the log was changed by somebody who does not append")

// News gives the entries behind the last one that this store knows, and reads nothing else. It is for whoever follows a
// log that another program writes.
func (s *Store) News(ctx context.Context) ([]log.Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.news(ctx)
}

func (s *Store) news(ctx context.Context) (out []log.Entry, err error) {
	chain := s.chain
	if err := s.read(ctx, &chain, func(e log.Entry) { out = append(out, e) }); err != nil {
		return nil, err
	}
	s.chain = chain
	return out, nil
}

// catchUp reads what others have added behind the last entry that this store knows.
func (s *Store) catchUp(ctx context.Context) error {
	_, err := s.news(ctx)
	return err
}

// maxAtOnce is how many entries are fetched side by side. Each can have log.MaxLine bytes.
const maxAtOnce = 8

var (
	errGone    = errors.New("the entry is gone")
	errTooLong = errors.New("the object is too long")
)

// The most bytes that an object may have, with room for a seal that is written as text. More is neither written nor
// read. A blob has no bound.
const (
	maxEntry = 2 * log.MaxLine
	maxItem  = 2*log.MaxItem + 64<<10
)

// read gives the entries from the next one of the chain to the last one.
func (s *Store) read(ctx context.Context, chain *log.Chain, give func(log.Entry)) error {
	folder, after := s.folder+"log/", ""
	if chain.Next() > 1 {
		after = s.entryKey(chain.Next() - 1)
	}
	for {
		page, err := s.cfg.Objects.List(ctx, folder, after)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		for len(page) > 0 {
			some := page[:min(maxAtOnce, len(page))]
			page = page[len(some):]
			lines := make([][]byte, len(some))
			failed := make([]error, len(some))
			var wg sync.WaitGroup
			for i, o := range some {
				wg.Go(func() {
					var there bool
					if lines[i], there, failed[i] = s.fetch(ctx, o.Key, maxEntry); !there && failed[i] == nil {
						failed[i] = errGone
					}
				})
			}
			wg.Wait()
			for i, o := range some {
				next := chain.Next()
				// The numbers have no gap, and nothing else lies in this folder.
				if want := s.entryKey(next); o.Key != want {
					return &log.LineError{Line: next, Err: fmt.Errorf("%q stands in its place", strings.TrimPrefix(o.Key, folder))}
				}
				switch err := failed[i]; {
				case errors.Is(err, ErrSeal), errors.Is(err, errGone), errors.Is(err, errTooLong):
					return &log.LineError{Line: next, Err: err}
				case err != nil: // nobody could look, so this says nothing against the log
					return fmt.Errorf("entry %d: %w", next, err)
				}
				e, err := chain.Read(lines[i])
				if err != nil {
					return &log.LineError{Line: next, Err: err}
				}
				if err := s.checkRun(e); err != nil {
					return err
				}
				give(e)
				after = o.Key
			}
		}
	}
}

// checkRun refuses the log of another run under the name of this one.
func (s *Store) checkRun(e log.Entry) error {
	if start, ok := e.Body.(*log.Start); ok && start.Run != s.run {
		return &log.LineError{Line: e.Seq, Err: fmt.Errorf("this is the log of %s and not of %s", start.Run, s.run)}
	}
	return nil
}

func (s *Store) PutBlob(ctx context.Context, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:])
	key := s.folder + "blobs/" + name
	object, err := s.seal(ctx, key, data, 0)
	if err != nil {
		return "", err
	}
	// Without a condition, so that a blob that was damaged is whole again.
	return name, s.cfg.Objects.Put(ctx, key, bytes.NewReader(object), int64(len(object)))
}

func (s *Store) GetBlob(ctx context.Context, sum string, offset, length int64) ([]byte, error) {
	if err := log.CheckDigest(sum); err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, errors.New("offset is under 0")
	}
	data, there, err := s.fetch(ctx, s.folder+"blobs/"+sum, 0)
	switch {
	case errors.Is(err, ErrSeal):
		return nil, fmt.Errorf("blob %s: %w: %w", sum, log.ErrDamaged, err)
	case err != nil:
		return nil, fmt.Errorf("blob %s: %w", sum, err)
	case !there:
		return nil, fmt.Errorf("blob %s: %w", sum, log.ErrNotFound)
	}
	if got := sha256.Sum256(data); hex.EncodeToString(got[:]) != sum {
		return nil, fmt.Errorf("blob %s: %w", sum, log.ErrDamaged)
	}
	data = data[min(offset, int64(len(data))):]
	if length >= 0 {
		data = data[:min(length, int64(len(data)))]
	}
	return data, nil
}

func (s *Store) PutItem(ctx context.Context, id string, data []byte) error {
	if err := log.CheckItemID(id); err != nil {
		return err
	}
	if len(data) > log.MaxItem {
		return fmt.Errorf("an item has at most %d bytes", log.MaxItem)
	}
	key := s.folder + "inbox/" + id
	object, err := s.seal(ctx, key, data, maxItem)
	if err != nil {
		return err
	}
	won, err := s.cfg.Objects.PutIfAbsent(ctx, key, bytes.NewReader(object), int64(len(object)))
	if err != nil || won {
		return err
	}
	old, there, err := s.fetch(ctx, key, maxItem)
	switch {
	case err != nil:
		return fmt.Errorf("item %s: %w", id, err)
	case !there:
		return nil // the holder has just taken it
	case !bytes.Equal(old, data):
		return fmt.Errorf("item %s: %w", id, log.ErrConflict)
	}
	return nil
}

func (s *Store) Items(ctx context.Context) ([]log.Item, error) {
	var items []log.Item
	folder, after := s.folder+"inbox/", ""
	for {
		page, err := s.cfg.Objects.List(ctx, folder, after)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return items, nil
		}
		for _, o := range page {
			after = o.Key
			id := strings.TrimPrefix(o.Key, folder)
			if log.CheckItemID(id) != nil {
				return nil, fmt.Errorf("the inbox holds %q, which is no item", id)
			}
			data, there, err := s.fetch(ctx, o.Key, maxItem)
			if err != nil {
				return nil, fmt.Errorf("item %s: %w", id, err)
			}
			if !there {
				continue // the holder has just taken it
			}
			items = append(items, log.Item{ID: id, Data: data})
		}
	}
}

func (s *Store) DoneItem(ctx context.Context, id string) error {
	if err := log.CheckItemID(id); err != nil {
		return err
	}
	return s.cfg.Objects.Delete(ctx, s.folder+"inbox/"+id)
}

// markLen is the length of the random bytes at the front of each object. They tell the write of one process from that of
// another, also when both have the same bytes to write and the seal gives the same for them.
const markLen = 16

// seal gives the object for some bytes. It refuses one of more than most bytes if most is not 0, since nobody could read
// it again.
func (s *Store) seal(ctx context.Context, key string, data []byte, most int) ([]byte, error) {
	sealed, err := s.cfg.Seal(ctx, key, data)
	if err != nil {
		return nil, fmt.Errorf("sealing: %w", err)
	}
	if most > 0 && markLen+len(sealed) > most {
		return nil, fmt.Errorf("%w: sealed it has %d bytes, and %d are allowed", errTooLong, markLen+len(sealed), most)
	}
	object := make([]byte, markLen, markLen+len(sealed))
	_, _ = rand.Read(object) // it never fails
	return append(object, sealed...), nil
}

// get gives the bytes of an object and says whether there is one. It refuses more than most bytes if most is not 0.
func (s *Store) get(ctx context.Context, key string, most int64) (object []byte, there bool, err error) {
	r, err := s.cfg.Objects.Get(ctx, key)
	if errs.Is(err, "not_found") {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer r.Close()
	var src io.Reader = r
	if most > 0 {
		src = io.LimitReader(r, most+1)
	}
	if object, err = io.ReadAll(src); err != nil {
		return nil, false, err
	}
	if most > 0 && int64(len(object)) > most {
		return nil, false, fmt.Errorf("%w: it has more than %d bytes", errTooLong, most)
	}
	return object, true, nil
}

// fetch gives what was sealed.
func (s *Store) fetch(ctx context.Context, key string, most int64) (data []byte, there bool, err error) {
	object, there, err := s.get(ctx, key, most)
	if err != nil || !there {
		return nil, false, err
	}
	if len(object) < markLen {
		return nil, false, fmt.Errorf("%w: it is too short", ErrSeal)
	}
	if data, err = s.cfg.Open(ctx, key, object[markLen:]); err != nil {
		return nil, false, fmt.Errorf("opening: %w", err)
	}
	return data, true, nil
}

// DeleteRun removes every object of a run. Nobody may hold the run any more: a holder that goes on would leave an entry
// behind. A bucket that keeps versions keeps the old ones, and whoever runs the store has to remove those.
func DeleteRun(ctx context.Context, cfg Config, run string) error {
	if err := cfg.check(); err != nil {
		return err
	}
	if err := log.CheckRunID(run); err != nil {
		return err
	}
	for {
		page, err := cfg.Objects.List(ctx, cfg.folder(run), "")
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		for _, o := range page {
			if err := cfg.Objects.Delete(ctx, o.Key); err != nil {
				return err
			}
		}
	}
}

// provers is how many writers Prove lets run against each other.
const provers = 50

// ErrNoCondition says that the object store does not keep its promise for PutIfAbsent. No log may be kept there.
var ErrNoCondition = errors.New("objstore: this object store does not honour a write that asks for an absent key")

// Prove writes one key from 50 goroutines and gives ErrNoCondition unless exactly one of them wins and its bytes are
// the ones that stay. Run it before the first use of a store: some stores do not know the condition and let everybody
// win. It can only find such a store, and no test shows that a race never goes wrong. Any other error says that there is
// no proof, not that the store is bad: an answer can get lost, or a store can refuse writers that meet. Then try again.
func Prove(ctx context.Context, objects Objects, prefix string) error {
	key := prefix + "prove/" + rand.Text()
	won, failed := make([]bool, provers), make([]error, provers)
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for i := range provers {
		wg.Go(func() {
			<-begin
			data := strconv.Itoa(i)
			won[i], failed[i] = objects.PutIfAbsent(ctx, key, strings.NewReader(data), int64(len(data)))
		})
	}
	close(begin)
	wg.Wait()
	defer func() { _ = objects.Delete(context.WithoutCancel(ctx), key) }()
	winner, winners := "", 0
	for i, w := range won {
		if w {
			winner = strconv.Itoa(i)
			winners++
		}
	}
	if winners > 1 {
		return fmt.Errorf("%w: %d of %d writers won", ErrNoCondition, winners, provers)
	}
	if err := errors.Join(failed...); err != nil {
		return fmt.Errorf("objstore: the proof could not be made: %w", err)
	}
	if winners == 0 {
		return errors.New("objstore: the proof could not be made: nobody heard that he won")
	}
	r, err := objects.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("objstore: the proof could not be made: %w", err)
	}
	defer r.Close()
	there, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("objstore: the proof could not be made: %w", err)
	}
	if string(there) != winner {
		return fmt.Errorf("%w: a writer that lost has written", ErrNoCondition)
	}
	return nil
}
