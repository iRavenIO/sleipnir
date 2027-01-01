package trace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	sendEvery = 5 * time.Second
	lastTry   = 5 * time.Second
	// batch is the most spans of a request, and most the spans that wait while Saga is away.
	batch = 100
	most  = 1000
)

// Saga takes spans.
type Saga struct {
	// Base is the address of the installation.
	Base string
	// Dropped counts the spans that could not be sent.
	Dropped atomic.Int64
}

var client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// send says whether it makes sense to try again after an error.
func (s *Saga) send(ctx context.Context, token string, spans []Span) (again bool, err error) {
	data, err := json.Marshal(map[string]any{"spans": spans})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Base+"/saga/v1/spans", bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return true, err
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode == http.StatusAccepted {
		return false, nil
	}
	return res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests, fmt.Errorf("saga answered %d", res.StatusCode)
}

// Keep sends the spans of a run until ctx ends, and then what is left. The run never waits for it: what Saga does not take
// is dropped and counted. An installation without Saga, or a run without the right to send, drops them all.
func (s *Saga) Keep(ctx context.Context, r *Run, token func(context.Context) (string, error)) {
	var waiting []Span
	refused, dropped := false, 0
	flush := func(ctx context.Context) {
		waiting = append(waiting, r.Take()...)
		if over := len(waiting) - most; over > 0 {
			waiting, dropped = waiting[over:], dropped+over
		}
		for len(waiting) > 0 && !refused {
			key, err := token(ctx)
			if err != nil {
				return
			}
			n := min(batch, len(waiting))
			again, err := s.send(ctx, key, waiting[:n])
			if err != nil {
				refused = !again
				return
			}
			waiting = waiting[n:]
		}
	}
	tick := time.NewTicker(sendEvery)
	defer tick.Stop()
	for ctx.Err() == nil {
		select {
		case <-tick.C:
			flush(ctx)
		case <-ctx.Done():
		}
	}
	last, cancel := context.WithTimeout(context.WithoutCancel(ctx), lastTry)
	defer cancel()
	flush(last)
	if dropped += len(waiting); dropped > 0 {
		s.Dropped.Add(int64(dropped))
		logx.Event(last, "run.spans_dropped", logx.ID(r.id), logx.ErrorKind("saga"))
	}
}
