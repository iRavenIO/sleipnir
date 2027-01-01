package runs

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/sealer"

	"github.com/iRavenIO/sleipnir/log/objstore"
)

// sealKey is the key of the key service that seals the data key of each run.
const sealKey = "odin-sleipnir-runs"

const dataKeyLen = 32

// KeyService seals and opens data keys. *sealer.Sealer is one.
type KeyService interface {
	Seal(ctx context.Context, key string, plaintext []byte, aad string) (string, error)
	Open(ctx context.Context, key string, sealed string, aad string) ([]byte, error)
}

var _ KeyService = (*sealer.Sealer)(nil)

// Logs are the logs of the runs in the object store. Each run has a data key of its own. So nobody reads a log without the
// key service, and a run whose row is gone is lost for good, also in a bucket that keeps old versions.
//
// All that belongs to a run is below <id>/, its subagents too.
type Logs struct {
	// Objects gives the object store that the settings name now.
	Objects func(ctx context.Context) (objstore.Objects, error)
	Keys    KeyService
	Tenant  string
}

// place is what the data key of a run belongs to. It opens for nothing else.
func (l *Logs) place(run string) string { return "sleipnir_runs/" + l.Tenant + "/" + run + "/data_key" }

// NewKey makes the data key of a run and gives it sealed.
func (l *Logs) NewKey(ctx context.Context, run string) (sealed string, err error) {
	key := make([]byte, dataKeyLen)
	defer clear(key)
	_, _ = rand.Read(key) // it never fails
	return l.Keys.Seal(ctx, sealKey, key, l.place(run))
}

func (l *Logs) folder(run string) string { return run + "/" }

// Open opens the log of a run with its sealed data key.
func (l *Logs) Open(ctx context.Context, run, sealedKey string) (*objstore.Store, error) {
	key, err := l.Keys.Open(ctx, sealKey, sealedKey, l.place(run))
	if err != nil {
		return nil, err
	}
	defer clear(key)
	cfg := objstore.Config{Prefix: l.folder(run)}
	if cfg.Seal, cfg.Open, err = sealing(key); err != nil {
		return nil, err
	}
	if cfg.Objects, err = l.Objects(ctx); err != nil {
		return nil, err
	}
	return objstore.New(ctx, cfg, run)
}

// First keeps what a create asks for, sealed as the log is. Of several creates of one run the first one counts: each gets what
// that one has kept.
func (l *Logs) First(ctx context.Context, run, sealedKey string, asked []byte) ([]byte, error) {
	key, err := l.Keys.Open(ctx, sealKey, sealedKey, l.place(run))
	if err != nil {
		return nil, err
	}
	defer clear(key)
	seal, open, err := sealing(key)
	if err != nil {
		return nil, err
	}
	objects, err := l.Objects(ctx)
	if err != nil {
		return nil, err
	}
	name := l.folder(run) + "create"
	sealed, err := seal(ctx, name, asked)
	if err != nil {
		return nil, err
	}
	won, err := objects.PutIfAbsent(ctx, name, bytes.NewReader(sealed), int64(len(sealed)))
	if err != nil || won {
		return asked, err
	}
	there, err := objects.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = there.Close() }()
	if sealed, err = io.ReadAll(there); err != nil {
		return nil, err
	}
	return open(ctx, name, sealed)
}

// Live gives the way to seal what a worker tells of a run before it is in the log, and the way to read it, both with the
// data key of the run.
func (l *Logs) Live(ctx context.Context, run, sealedKey string) (seal func([]byte) []byte, open func([]byte) ([]byte, error), err error) {
	key, err := l.Keys.Open(ctx, sealKey, sealedKey, l.place(run))
	if err != nil {
		return nil, nil, err
	}
	defer clear(key)
	aead, err := cipherOf(key)
	if err != nil {
		return nil, nil, err
	}
	// No object has this name.
	name := []byte("live/" + run)
	return func(data []byte) []byte { return aead.Seal(nil, nil, data, name) },
		func(sealed []byte) ([]byte, error) { return aead.Open(nil, nil, sealed, name) }, nil
}

// Remove deletes every object of a run. After an error it can be called again.
func (l *Logs) Remove(ctx context.Context, run string) error {
	objects, err := l.Objects(ctx)
	if err != nil {
		return err
	}
	for {
		page, err := objects.List(ctx, l.folder(run), "")
		// While somebody else removes the same run, a store can list a folder that has just lost its last object.
		page = slices.DeleteFunc(page, func(o blob.Object) bool { return strings.HasSuffix(o.Key, "/") })
		if err != nil || len(page) == 0 {
			return err
		}
		for _, o := range page {
			if err := objects.Delete(ctx, o.Key); err != nil {
				return err
			}
		}
	}
}

func cipherOf(key []byte) (cipher.AEAD, error) {
	if len(key) != dataKeyLen {
		return nil, errors.New("runs: a data key has another length")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// sealing seals objects with AES-256-GCM, each for its own name.
func sealing(key []byte) (objstore.Seal, objstore.Open, error) {
	aead, err := cipherOf(key)
	if err != nil {
		return nil, nil, err
	}
	seal := func(_ context.Context, name string, data []byte) ([]byte, error) {
		return aead.Seal(nil, nil, data, []byte(name)), nil
	}
	open := func(_ context.Context, name string, sealed []byte) ([]byte, error) {
		data, err := aead.Open(nil, nil, sealed, []byte(name))
		if err != nil {
			return nil, objstore.ErrSeal
		}
		return data, nil
	}
	return seal, open, nil
}
