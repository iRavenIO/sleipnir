package log

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// FileStore keeps a run in files:
//
//	<dir>/<run>.jsonl            the log
//	<dir>/<run>.lock             held during an append; it stays when it is free
//	<dir>/blobs/<sha256>         the blobs of all runs of the folder
//	<dir>/inbox/<run>/<id>.json  the inbox
//
// It needs a file system on which flock works, so not every network drive will do.
type FileStore struct {
	run   string
	log   string
	blobs string
	inbox string

	mu     sync.Mutex
	lock   *os.File
	file   *os.File
	chain  Chain
	size   int64
	broken error
}

var _ Store = (*FileStore)(nil)

// CreateFile makes the empty log of a new run. It refuses a run that has one.
func CreateFile(ctx context.Context, dir, run string) (*FileStore, error) {
	return openFile(ctx, dir, run, os.O_CREATE|os.O_EXCL)
}

// OpenFile opens the log of a run and reads it whole. An unfinished last line is cut off; everything else that is
// wrong refuses the log.
func OpenFile(ctx context.Context, dir, run string) (*FileStore, error) {
	return openFile(ctx, dir, run, 0)
}

func openFile(ctx context.Context, dir, run string, flag int) (_ *FileStore, err error) {
	if err := checkID(RunPrefix, run); err != nil {
		return nil, err
	}
	s := &FileStore{
		run:   run,
		log:   filepath.Join(dir, run+".jsonl"),
		blobs: filepath.Join(dir, "blobs"),
		inbox: filepath.Join(dir, "inbox", run),
	}
	if flag == 0 {
		if _, err := os.Stat(s.log); err != nil {
			return nil, err
		}
	}
	for _, d := range []string{s.blobs, s.inbox} {
		if err := makeDir(d); err != nil {
			return nil, err
		}
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	if s.lock, err = os.OpenFile(filepath.Join(dir, run+".lock"), os.O_RDWR|os.O_CREATE, 0o600); err != nil {
		return nil, err
	}
	if s.file, err = os.OpenFile(s.log, os.O_RDWR|flag, 0o600); err != nil {
		return nil, err
	}
	for _, d := range []string{dir, filepath.Join(dir, "inbox")} {
		if err := syncDir(d); err != nil {
			return nil, err
		}
	}
	if err = s.locked(ctx, func() error { return nil }); err != nil {
		return nil, err
	}
	return s, nil
}

// Next is the number of the entry that comes next, as far as this store has read.
func (s *FileStore) Next() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chain.Next()
}

// Close gives the files back.
func (s *FileStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken == nil {
		s.broken = fs.ErrClosed
	}
	var errs []error
	for _, f := range []*os.File{s.file, s.lock} {
		if f != nil {
			errs = append(errs, f.Close())
		}
	}
	s.file, s.lock = nil, nil
	return errors.Join(errs...)
}

func (s *FileStore) Append(ctx context.Context, expectSeq uint64, e Entry) (Entry, error) {
	var kept Entry
	err := s.locked(ctx, func() error {
		if next := s.chain.Next(); expectSeq != next {
			return fmt.Errorf("entry %d expected, the next is %d: %w", expectSeq, next, ErrConflict)
		}
		data, read, err := s.chain.Line(e)
		if err != nil {
			return fmt.Errorf("this entry cannot be written: %w", err)
		}
		if err := s.checkRun(read); err != nil {
			return err
		}
		data = append(data, '\n')
		_, err = s.file.WriteAt(data, s.size)
		if err == nil {
			err = s.file.Sync()
		}
		if err != nil {
			s.broken = fmt.Errorf("%w: %w", ErrBroken, err)
			return s.broken
		}
		if _, err := s.chain.Read(data[:len(data)-1]); err != nil {
			return err
		}
		s.size += int64(len(data))
		kept = read
		return nil
	})
	return kept, err
}

func (s *FileStore) Read(ctx context.Context, from uint64) ([]Entry, error) {
	var out []Entry
	err := s.locked(ctx, func() error {
		r := NewReader(io.NewSectionReader(s.file, 0, s.size))
		torn, err := r.end(func(e Entry) error {
			if e.Seq >= from {
				out = append(out, e)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if torn || !r.chain.Same(&s.chain) {
			return errChanged
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

var errChanged = errors.New("the log was changed by somebody who does not append")

// locked runs do while no other process writes, after it has read what others have added.
func (s *FileStore) locked(ctx context.Context, do func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		return s.broken
	}
	if err := lockFile(ctx, s.lock); err != nil {
		return fmt.Errorf("lock of %s: %w", s.run, err)
	}
	defer unlockFile(s.lock)
	if err := s.catchUp(); err != nil {
		return err
	}
	return do()
}

// catchUp reads what stands behind the last entry this store knows. The lock is held, so an unfinished line there
// belongs to nobody who still writes, and it is cut off.
func (s *FileStore) catchUp() error {
	mine, err := s.file.Stat()
	if err != nil {
		return err
	}
	there, err := os.Stat(s.log)
	if err != nil {
		return err
	}
	if !os.SameFile(mine, there) || mine.Size() < s.size {
		return errChanged
	}
	if mine.Size() == s.size {
		return nil
	}
	r := newReader(io.NewSectionReader(s.file, s.size, mine.Size()-s.size), s.chain)
	torn, err := r.end(s.checkRun)
	if err != nil {
		return err
	}
	if torn {
		if err := s.file.Truncate(s.size + r.good); err != nil {
			return err
		}
	}
	// A process that died between its write and its sync leaves whole lines that may not be on the disk yet.
	if err := s.file.Sync(); err != nil {
		s.broken = fmt.Errorf("%w: %w", ErrBroken, err)
		return s.broken
	}
	s.chain, s.size = r.chain, s.size+r.good
	return nil
}

// checkRun refuses the log of another run under the name of this one.
func (s *FileStore) checkRun(e Entry) error {
	if start, ok := e.Body.(*Start); ok && start.Run != s.run {
		return &LineError{e.Seq, fmt.Errorf("this is the log of %s and not of %s", start.Run, s.run)}
	}
	return nil
}

func (s *FileStore) PutBlob(_ context.Context, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:])
	return name, writeFile(s.blobs, name, data, os.Rename)
}

func (s *FileStore) GetBlob(_ context.Context, sum string, offset, length int64) ([]byte, error) {
	if err := checkDigest(sum); err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, errors.New("offset is under 0")
	}
	f, err := os.Open(filepath.Join(s.blobs, sum))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("blob %s: %w", sum, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	hash := sha256.New()
	src := io.TeeReader(f, hash)
	if _, err := io.CopyN(io.Discard, src, offset); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var out bytes.Buffer
	part := src
	if length >= 0 {
		part = io.LimitReader(src, length)
	}
	if _, err := io.Copy(&out, part); err != nil {
		return nil, err
	}
	if _, err := io.Copy(io.Discard, src); err != nil {
		return nil, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != sum {
		return nil, fmt.Errorf("blob %s: %w", sum, ErrDamaged)
	}
	return out.Bytes(), nil
}

func (s *FileStore) PutItem(_ context.Context, id string, data []byte) error {
	if err := checkID(ItemPrefix, id); err != nil {
		return err
	}
	if len(data) > MaxItem {
		return fmt.Errorf("an item has at most %d bytes", MaxItem)
	}
	name := id + ".json"
	err := writeFile(s.inbox, name, data, os.Link)
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	there, err := os.ReadFile(filepath.Join(s.inbox, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // The holder has just taken it.
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(there, data) {
		return fmt.Errorf("item %s: %w", id, ErrConflict)
	}
	return syncDir(s.inbox)
}

func (s *FileStore) Items(context.Context) ([]Item, error) {
	files, err := os.ReadDir(s.inbox)
	if err != nil {
		return nil, err
	}
	var items []Item
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".") {
			continue // A file that is still being written, or one of the system.
		}
		id, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok || checkID(ItemPrefix, id) != nil {
			return nil, fmt.Errorf("the inbox holds %q, which is no item", f.Name())
		}
		data, err := os.ReadFile(filepath.Join(s.inbox, f.Name()))
		if err != nil {
			return nil, err
		}
		items = append(items, Item{id, data})
	}
	return items, nil
}

func (s *FileStore) DoneItem(_ context.Context, id string) error {
	if err := checkID(ItemPrefix, id); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.inbox, id+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDir(s.inbox)
}

// writeFile writes and syncs a file under a name of its own and then gives it its place, so nobody sees half of it.
func writeFile(dir, name string, data []byte, place func(from, to string) error) error {
	f, err := os.CreateTemp(dir, ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := place(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDir(dir)
}

// makeDir makes a folder and those above it that are missing, and syncs the folder that each new one stands in.
func makeDir(dir string) error {
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return nil
	}
	above := filepath.Dir(dir)
	if above != dir {
		if err := makeDir(above); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return syncDir(above)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// lockFile waits for the lock. The system frees it when its process ends, also after a crash.
func lockFile(ctx context.Context, f *os.File) error {
	for wait := time.Millisecond; ; wait = min(2*wait, 20*time.Millisecond) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if got, err := tryLock(f); got || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}
