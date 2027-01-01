package objstore

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/log/logtest"
)

// memory is an object store of the test. Its fields break it in one way each.
type memory struct {
	mu      sync.Mutex
	objects map[string][]byte
	// careless lets every writer win, as a store does that does not know the condition.
	careless bool
	// lost lets the next write with a condition happen twice, as after an answer that got lost.
	lost bool
	// fails is what the next write with a condition gives. It has written if kept is set.
	fails error
	kept  bool
	// page is how many objects a list gives, 1,000 if it is 0.
	page int
}

func (m *memory) PutIfAbsent(_ context.Context, key string, r io.Reader, _ int64) (bool, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	if err := m.fails; err != nil {
		m.fails = nil
		if m.kept {
			m.objects[key] = data
		}
		return false, err
	}
	if _, there := m.objects[key]; there && !m.careless {
		return false, nil
	}
	m.objects[key] = data
	if m.lost {
		m.lost = false
		return false, nil
	}
	return true, nil
}

func (m *memory) Put(_ context.Context, key string, r io.Reader, _ int64) error {
	data, err := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = data
	return err
}

func (m *memory) Get(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, there := m.objects[key]
	if !there {
		return nil, errs.New("not_found")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memory) List(_ context.Context, prefix, after string) ([]blob.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	most := m.page
	if most == 0 {
		most = 1000
	}
	var out []blob.Object
	for _, key := range slices.Sorted(maps.Keys(m.objects)) {
		if strings.HasPrefix(key, prefix) && key > after && len(out) < most {
			out = append(out, blob.Object{Key: key, Size: int64(len(m.objects[key]))})
		}
	}
	return out, nil
}

func (m *memory) keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.objects))
}

// config seals with a fixed key and a fixed nonce. So the same bytes give the same seal, which is the hardest case for a
// store that has to tell its own write from that of another. Nobody may seal like this outside a test.
func config(t *testing.T, objects Objects) Config {
	t.Helper()
	block, err := aes.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	return Config{
		Objects: objects, Prefix: "logs/",
		Seal: func(_ context.Context, key string, data []byte) ([]byte, error) {
			return gcm.Seal(nil, nonce, data, []byte(key)), nil
		},
		Open: func(_ context.Context, key string, sealed []byte) ([]byte, error) {
			data, err := gcm.Open(nil, nonce, sealed, []byte(key))
			if err != nil {
				return nil, ErrSeal
			}
			return data, nil
		},
	}
}

func holder(cfg Config) logtest.Holder {
	return func(t *testing.T, run string) log.Store {
		t.Helper()
		s, err := New(t.Context(), cfg, run)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
}

func TestInMemory(t *testing.T) {
	logtest.Test(t, holder(config(t, &memory{objects: map[string][]byte{}, page: 3})))
}

// The same against a real store. The workflow starts one and names it in the environment.
func TestAgainstAServer(t *testing.T) {
	endpoint := os.Getenv("SLEIPNIR_TEST_S3")
	if endpoint == "" {
		t.Skip("SLEIPNIR_TEST_S3 names no object store; the workflow on GitHub has one")
	}
	objects, err := blob.Open(blob.Config{
		Endpoint: endpoint, Bucket: os.Getenv("SLEIPNIR_TEST_S3_BUCKET"),
		AccessKey: os.Getenv("SLEIPNIR_TEST_S3_KEY"), SecretKey: os.Getenv("SLEIPNIR_TEST_S3_SECRET"),
		Tenant: ids.New("tnt"), Product: "sleipnir",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config(t, objects)
	if err := Prove(t.Context(), objects, cfg.Prefix); err != nil {
		t.Fatal(err)
	}
	logtest.Test(t, holder(cfg))
	t.Run("a run is deleted", func(t *testing.T) { deleted(t, cfg) })
}

func begin(t *testing.T, cfg Config) (*Store, string) {
	t.Helper()
	run := log.NewRunID()
	s, err := New(t.Context(), cfg, run)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, 1, logtest.Start(run))
	return s, run
}

func put(t *testing.T, s *Store, seq uint64, b log.Body) {
	t.Helper()
	if _, err := s.Append(t.Context(), seq, log.NewEntry(time.Now(), b)); err != nil {
		t.Fatal(err)
	}
}

func deleted(t *testing.T, cfg Config) {
	one, run := begin(t, cfg)
	other, _ := begin(t, cfg)
	for _, s := range []*Store{one, other} {
		put(t, s, 2, &log.User{Text: "hello"})
		if _, err := s.PutBlob(t.Context(), []byte("blob")); err != nil {
			t.Fatal(err)
		}
		if err := s.PutItem(t.Context(), log.NewItemID(), []byte("item")); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := DeleteRun(t.Context(), cfg, run); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := cfg.Objects.List(t.Context(), cfg.folder(run), ""); err != nil || len(left) != 0 {
		t.Errorf("left are %v, %v", left, err)
	}
	if entries, err := other.Read(t.Context(), 1); err != nil || len(entries) != 2 {
		t.Errorf("the other run has %d entries, %v", len(entries), err)
	}
	if err := DeleteRun(t.Context(), cfg, "../"); err == nil {
		t.Error("a path was taken as a run")
	}
}

func TestDeleteRun(t *testing.T) { deleted(t, config(t, &memory{page: 2})) }

func TestTheLayout(t *testing.T) {
	m := &memory{}
	s, run := begin(t, config(t, m))
	id := log.NewItemID()
	sum, err := s.PutBlob(t.Context(), []byte("blob"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutItem(t.Context(), id, []byte("secret item")); err != nil {
		t.Fatal(err)
	}
	folder := "logs/runs/" + run + "/"
	if want := []string{folder + "blobs/" + sum, folder + "inbox/" + id, folder + "log/000000000001"}; !slices.Equal(m.keys(), want) {
		t.Errorf("got %q", m.keys())
	}
	for key, data := range m.objects {
		if bytes.Contains(data, []byte("secret")) || bytes.Contains(data, []byte("blob")) || bytes.Contains(data, []byte(run)) {
			t.Errorf("%s is not sealed", key)
		}
	}
}

func TestProve(t *testing.T) {
	m := &memory{}
	if err := Prove(t.Context(), m, "logs/"); err != nil || len(m.keys()) != 0 {
		t.Errorf("got %v, left are %v", err, m.keys())
	}
	if err := Prove(t.Context(), &memory{careless: true}, ""); !errors.Is(err, ErrNoCondition) {
		t.Errorf("a store without the condition gave %v", err)
	}
	// The answer to the winner got lost. That says nothing against the store.
	if err := Prove(t.Context(), &memory{lost: true}, ""); err == nil || errors.Is(err, ErrNoCondition) {
		t.Errorf("a lost answer gave %v", err)
	}
	if err := Prove(t.Context(), &memory{careless: true, fails: errors.New("one answer got lost")}, ""); !errors.Is(err, ErrNoCondition) {
		t.Errorf("a store without the condition, and a failure, gave %v", err)
	}
	away := errors.New("the store is away")
	if err := Prove(t.Context(), &memory{fails: away}, ""); !errors.Is(err, away) || errors.Is(err, ErrNoCondition) {
		t.Errorf("a store that is away gave %v", err)
	}
}

// The answer to a write got lost, and the client wrote again and heard that the key is there. It is its own entry.
func TestAnAnswerThatGotLost(t *testing.T) {
	m := &memory{}
	s, run := begin(t, config(t, m))
	m.lost = true
	put(t, s, 2, &log.User{Text: "a"})
	put(t, s, 3, &log.User{Text: "b"})
	if again, err := New(t.Context(), s.cfg, run); err != nil || again.chain.Next() != 4 {
		t.Errorf("got %v", err)
	}
}

// After a write that failed nobody knows what is there, so the store stops. Opened again, it reads that.
func TestAWriteThatFails(t *testing.T) {
	for _, kept := range []bool{false, true} {
		m := &memory{}
		s, run := begin(t, config(t, m))
		m.fails, m.kept = errors.New("the line was cut"), kept
		if _, err := s.Append(t.Context(), 2, log.NewEntry(time.Now(), &log.User{Text: "a"})); !errors.Is(err, log.ErrBroken) {
			t.Errorf("got %v", err)
		}
		if _, err := s.Append(t.Context(), 2, log.NewEntry(time.Now(), &log.User{Text: "a"})); !errors.Is(err, log.ErrBroken) {
			t.Errorf("the store went on: %v", err)
		}
		again, err := New(t.Context(), s.cfg, run)
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if kept {
			want = 2
		}
		if entries, err := again.Read(t.Context(), 1); err != nil || len(entries) != want {
			t.Errorf("kept %v: %d entries, %v", kept, len(entries), err)
		}
	}
}

// Whatever somebody does to the objects of a log, it is refused and never read as something else.
func TestALogThatWasChanged(t *testing.T) {
	for name, change := range map[string]func(objects map[string][]byte, key func(n int) string){
		"an entry is gone":          func(o map[string][]byte, key func(int) string) { delete(o, key(2)) },
		"the first is gone":         func(o map[string][]byte, key func(int) string) { delete(o, key(1)) },
		"two changed places":        func(o map[string][]byte, key func(int) string) { o[key(2)], o[key(3)] = o[key(3)], o[key(2)] },
		"one was copied to the end": func(o map[string][]byte, key func(int) string) { o[key(5)] = o[key(4)] },
		"a byte is different":       func(o map[string][]byte, key func(int) string) { o[key(3)][30] ^= 1 },
		"one is cut":                func(o map[string][]byte, key func(int) string) { o[key(3)] = o[key(3)][:5] },
		"something else lies there": func(o map[string][]byte, key func(int) string) { o[key(3)+"x"] = o[key(3)] },
	} {
		t.Run(name, func(t *testing.T) {
			m := &memory{}
			s, run := begin(t, config(t, m))
			for seq := uint64(2); seq <= 4; seq++ {
				put(t, s, seq, &log.User{Text: "hello"})
			}
			change(m.objects, func(n int) string { return s.entryKey(uint64(n)) })
			var refused *log.LineError
			if _, err := New(t.Context(), s.cfg, run); !errors.As(err, &refused) {
				t.Errorf("opened, it gave %v", err)
			}
			if _, err := s.Read(t.Context(), 1); err == nil {
				t.Error("it was read")
			}
		})
	}
	// The end of a log can be cut off without a trace. Only a holder that has read it, or a keeper, can tell.
	m := &memory{}
	s, _ := begin(t, config(t, m))
	put(t, s, 2, &log.User{Text: "hello"})
	delete(m.objects, s.entryKey(2))
	if _, err := s.Read(t.Context(), 1); err == nil {
		t.Error("a holder did not see that its log is shorter")
	}
}

// Somebody took the last entry away and another holder wrote it anew. The first holder does not go on behind it.
func TestAnEntryThatWasWrittenAnew(t *testing.T) {
	m := &memory{}
	a, run := begin(t, config(t, m))
	put(t, a, 2, &log.User{Text: "a"})
	delete(m.objects, a.entryKey(2))
	b, err := New(t.Context(), a.cfg, run)
	if err != nil {
		t.Fatal(err)
	}
	put(t, b, 2, &log.User{Text: "b"})
	put(t, b, 3, &log.User{Text: "b"})
	if entries, err := a.Read(t.Context(), 1); !errors.Is(err, errChanged) {
		t.Errorf("got %v, %v", entries, err)
	}
	if _, err := a.Append(t.Context(), 4, log.NewEntry(time.Now(), &log.User{Text: "a"})); err == nil {
		t.Error("the first holder went on")
	}
}

// The service with the keys is away or does not know a key. Nothing is lost by that: no item is passed over, no blob is
// called damaged or missing.
func TestOpenThatCannotLook(t *testing.T) {
	for _, away := range []error{errs.New("not_found"), errors.New("the key service is away"), context.Canceled} {
		m := &memory{}
		cfg := config(t, m)
		s, run := begin(t, cfg)
		id := log.NewItemID()
		if err := s.PutItem(t.Context(), id, []byte("stop")); err != nil {
			t.Fatal(err)
		}
		sum, err := s.PutBlob(t.Context(), []byte("blob"))
		if err != nil {
			t.Fatal(err)
		}
		s.cfg.Open = func(context.Context, string, []byte) ([]byte, error) { return nil, away }
		if items, err := s.Items(t.Context()); !errors.Is(err, away) {
			t.Errorf("%v: %v, %v", away, items, err)
		}
		if err := s.PutItem(t.Context(), id, []byte("other")); !errors.Is(err, away) {
			t.Errorf("%v: an item gave %v", away, err)
		}
		if _, err := s.GetBlob(t.Context(), sum, 0, 1); !errors.Is(err, away) || errors.Is(err, log.ErrDamaged) || errors.Is(err, log.ErrNotFound) {
			t.Errorf("%v: a blob gave %v", away, err)
		}
		var refused *log.LineError
		if _, err := New(t.Context(), s.cfg, run); !errors.Is(err, away) || errors.As(err, &refused) {
			t.Errorf("%v: the log gave %v", away, err)
		}
	}
}

func TestAnObjectThatIsTooLong(t *testing.T) {
	m := &memory{}
	s, _ := begin(t, config(t, m))
	m.objects[s.folder+"inbox/"+log.NewItemID()] = make([]byte, maxItem+1)
	if _, err := s.Items(t.Context()); err == nil || errors.Is(err, ErrSeal) {
		t.Errorf("got %v", err)
	}
}

// An entry that is sealed as it should be and is no entry names its place.
func TestAnEntryThatIsNone(t *testing.T) {
	m := &memory{}
	s, run := begin(t, config(t, m))
	object, err := s.seal(t.Context(), s.entryKey(2), []byte("{}"), 0)
	if err != nil {
		t.Fatal(err)
	}
	m.objects[s.entryKey(2)] = object
	var refused *log.LineError
	if _, err := New(t.Context(), s.cfg, run); !errors.As(err, &refused) || refused.Line != 2 {
		t.Errorf("got %v", err)
	}
}

// What nobody could read again is not written.
func TestASealThatGrowsTooMuch(t *testing.T) {
	m := &memory{}
	s, run := begin(t, config(t, m))
	seal := s.cfg.Seal
	s.cfg.Seal = func(ctx context.Context, key string, data []byte) ([]byte, error) {
		return append(make([]byte, maxEntry), data...), nil
	}
	if _, err := s.Append(t.Context(), 2, log.NewEntry(time.Now(), &log.User{Text: "a"})); !errors.Is(err, errTooLong) {
		t.Errorf("an entry gave %v", err)
	}
	if err := s.PutItem(t.Context(), log.NewItemID(), []byte("a")); !errors.Is(err, errTooLong) {
		t.Errorf("an item gave %v", err)
	}
	if len(m.keys()) != 1 {
		t.Errorf("written is %v", m.keys())
	}
	s.cfg.Seal = seal
	put(t, s, 2, &log.User{Text: "a"})
	if _, err := New(t.Context(), s.cfg, run); err != nil {
		t.Error(err)
	}
}

func TestABlobThatWasChanged(t *testing.T) {
	m := &memory{}
	s, _ := begin(t, config(t, m))
	sum, err := s.PutBlob(t.Context(), []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	m.objects[s.folder+"blobs/"+sum][20] ^= 1
	if got, err := s.GetBlob(t.Context(), sum, 0, 2); !errors.Is(err, log.ErrDamaged) || got != nil {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := s.PutBlob(t.Context(), []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetBlob(t.Context(), sum, 0, 2); err != nil || string(got) != "he" {
		t.Errorf("put again it gave %q, %v", got, err)
	}
}

// Whoever follows a log reads each entry once, and the old ones only at the start.
func TestNews(t *testing.T) {
	cfg := config(t, &memory{page: 2})
	writer, run := begin(t, cfg)
	reader, err := New(t.Context(), cfg, run)
	if err != nil {
		t.Fatal(err)
	}
	for next, n := uint64(2), 0; n < 4; n++ {
		for i := range n {
			put(t, writer, next+uint64(i), &log.ModelStart{Call: int(next) + i})
		}
		news, err := reader.News(t.Context())
		if err != nil || len(news) != n || n > 0 && news[0].Seq != next {
			t.Errorf("%d news, not %d: %v", len(news), n, err)
		}
		next += uint64(n)
	}
}
