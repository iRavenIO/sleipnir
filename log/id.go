package log

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"time"
)

// The heads of the ids. A ULID follows: 26 letters that sort by the time they were made.
const (
	RunPrefix  = "slr_"
	AskPrefix  = "sla_"
	ItemPrefix = "sli_"
)

const (
	ulidLen      = 26
	ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
)

// NewRunID makes the id of a run.
func NewRunID() string { return RunPrefix + ids.next(time.Now()) }

// ChildRunID gives the id of the run that the entry seq of another run has started. It is the same one each time.
func ChildRunID(parent string, seq uint64) string {
	const timeLen = 10 // the letters of a ULID that hold its time
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d", parent, seq))
	id := []byte(strings.TrimPrefix(parent, RunPrefix))[:timeLen]
	for _, b := range sum[:ulidLen-timeLen] {
		id = append(id, ulidAlphabet[b&31])
	}
	return RunPrefix + string(id)
}

// NewAskID makes the id of a question to the person.
func NewAskID() string { return AskPrefix + ids.next(time.Now()) }

// NewItemID makes the id of an item of the inbox.
func NewItemID() string { return ItemPrefix + ids.next(time.Now()) }

var ids ulids

// ulids makes ULIDs that rise within one process, also within one millisecond and when the clock steps back.
type ulids struct {
	mu   sync.Mutex
	last [16]byte
}

func (u *ulids) next(now time.Time) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var id [16]byte
	binary.BigEndian.PutUint64(id[:8], uint64(now.UnixMilli())<<16)
	if string(id[:6]) > string(u.last[:6]) {
		rand.Read(id[6:])
	} else {
		id = u.last
		for i := len(id) - 1; i >= 0; i-- {
			id[i]++
			if id[i] != 0 {
				break
			}
		}
	}
	u.last = id
	return encodeULID(id)
}

func encodeULID(id [16]byte) string {
	hi, lo := binary.BigEndian.Uint64(id[:8]), binary.BigEndian.Uint64(id[8:])
	var out [ulidLen]byte
	for i := ulidLen - 1; i >= 0; i-- {
		out[i] = ulidAlphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:])
}

// checkID refuses everything that is not the prefix and a ULID in capitals. An id becomes the name of a file, so
// nothing else may pass.
func checkID(prefix, id string) error {
	ulid, ok := strings.CutPrefix(id, prefix)
	if ok && len(ulid) == ulidLen && ulid[0] <= '7' && strings.Trim(ulid, ulidAlphabet) == "" {
		return nil
	}
	return fmt.Errorf("%.64q is not an id of the form %s and a ULID", id, prefix)
}

// checkDigest refuses everything that is not a SHA-256 in small hexadecimal letters.
func checkDigest(sum string) error {
	if len(sum) == 64 && strings.Trim(sum, "0123456789abcdef") == "" {
		return nil
	}
	return fmt.Errorf("%.80q is not a SHA-256 in small hexadecimal letters", sum)
}

// CheckRunID refuses everything that is not the id of a run. It is for stores, which make paths of ids.
func CheckRunID(id string) error { return checkID(RunPrefix, id) }

// CheckItemID refuses everything that is not the id of an item of the inbox.
func CheckItemID(id string) error { return checkID(ItemPrefix, id) }

// CheckDigest refuses everything that is not a SHA-256 in small hexadecimal letters.
func CheckDigest(sum string) error { return checkDigest(sum) }
