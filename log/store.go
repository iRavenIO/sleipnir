package log

import (
	"context"
	"errors"
)

var (
	// ErrConflict says that the number of an append is not the next one: somebody else holds the run. The caller must
	// stop. PutItem gives it when another item has the same id.
	ErrConflict = errors.New("somebody else has written here")
	// ErrBroken says that a write failed in the middle, so nobody knows what the disk holds. The store does nothing
	// more. Opened again, it reads what is there.
	ErrBroken = errors.New("a write failed, open the log again")
	// ErrNotFound says that there is no such blob.
	ErrNotFound = errors.New("not found")
	// ErrDamaged says that a blob is not what its name says.
	ErrDamaged = errors.New("the bytes of this blob are not those of its name")
)

// MaxItem is the size in bytes that an item of the inbox may have. Its text fits into the line of an entry also when
// every byte of it has to be escaped.
const MaxItem = 2 << 20

// Item is something that waits for the holder of a run: a message, an answer, an interrupt, a stop.
type Item struct {
	ID   string
	Data []byte
}

// Store keeps the log of one run, its blobs and its inbox. Only the holder of the run appends; everybody else writes
// to the inbox.
type Store interface {
	// Append adds an entry made with NewEntry and gives it back with its number and its place in the chain. It succeeds
	// only if expectSeq is the next number, otherwise the error is ErrConflict and nothing is written. When it returns
	// without an error, the entry is kept. After any other error it may be kept or not, and only the log can tell.
	Append(ctx context.Context, expectSeq uint64, e Entry) (Entry, error)
	// Read checks the whole log and gives the entries from the number from on.
	Read(ctx context.Context, from uint64) ([]Entry, error)

	// PutBlob keeps bytes under their SHA-256, which it gives back.
	PutBlob(ctx context.Context, data []byte) (string, error)
	// GetBlob gives up to length bytes from offset on, and all that follow when length is under 0. Past the end it gives
	// nothing. The whole blob is checked against its name each time.
	GetBlob(ctx context.Context, sha256 string, offset, length int64) ([]byte, error)

	// PutItem adds an item to the inbox. The same item twice is one item.
	PutItem(ctx context.Context, id string, data []byte) error
	// Items gives what waits, in the order of the ids.
	Items(ctx context.Context) ([]Item, error)
	// DoneItem takes an item out of the inbox once it stands in the log. The log keeps its id, so a holder knows an item
	// that is put a second time.
	DoneItem(ctx context.Context, id string) error
}
