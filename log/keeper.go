package log

import (
	"context"
	"sync"
)

// HeadKeeper keeps, outside the log, how far each run has come. A log can be put back to an older copy of itself, and
// such a copy is whole and has a right chain. Only a number that stands somewhere else shows that something is missing.
type HeadKeeper interface {
	// Note says that the run has an entry with this number. The number that is kept only ever rises.
	Note(ctx context.Context, run string, seq uint64) error
	// Last gives the number. A run that the keeper never heard of is not known.
	Last(ctx context.Context, run string) (seq uint64, known bool, err error)
}

// MemoryKeeper is a keeper for tests. It forgets everything when the process ends. The zero value is ready.
type MemoryKeeper struct {
	mu   sync.Mutex
	runs map[string]uint64
}

func (k *MemoryKeeper) Note(ctx context.Context, run string, seq uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.runs == nil {
		k.runs = map[string]uint64{}
	}
	k.runs[run] = max(k.runs[run], seq)
	return nil
}

func (k *MemoryKeeper) Last(ctx context.Context, run string) (uint64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	seq, known := k.runs[run]
	return seq, known, nil
}
