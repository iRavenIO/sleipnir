// Package cred gives each run its credential: the token with which it calls the other products of Odin for its user, and
// with no more rights than the run needs. Heimdall makes it, and the service keeps it sealed.
package cred

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

var (
	// ErrNone says that the run has no credential that is good. It gets one when its user sends something, and a run of a client when
	// the service has its key.
	ErrNone = errors.New("the run has no credential")
	// ErrNoKey says that no administrator has given the service its key.
	ErrNoKey = errors.New("the service has no key for its runs")
	// ErrAway says that Heimdall gave no answer that can be used.
	ErrAway = errors.New("heimdall does not answer")
)

// Refused is a refusal of Heimdall. Code is the one of its answer.
type Refused struct{ Code string }

func (r *Refused) Error() string { return "heimdall refused: " + r.Code }

const (
	minutes   = 60
	maxAnswer = 64 << 10
)

// scopes are all that a run may do in Odin: ask a model, and tell Saga of its work.
var scopes = []string{"huginn.call", "saga.ingest"}

// Credential is a token and when it ends.
type Credential struct {
	Token string
	Ends  time.Time
}

// Heimdall makes and ends credentials.
type Heimdall struct {
	// Base is the address of the installation.
	Base string
	// Key gives the key of the service, or nothing if there is none.
	Key func(ctx context.Context) ([]byte, error)
}

// It follows no redirect: the key would go along.
var client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (h *Heimdall) call(ctx context.Context, method, path string, body, into any) error {
	key, err := h.Key(ctx)
	if err != nil {
		return err
	}
	defer clear(key)
	if len(key) == 0 {
		return ErrNoKey
	}
	var data []byte
	if body != nil {
		if data, err = json.Marshal(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, h.Base+"/heimdall/v1/run-credentials"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+string(key))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return ErrAway // the error itself can name the address
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err != nil {
		return ErrAway
	}
	switch {
	case res.StatusCode < 300:
		if into == nil {
			return nil
		}
		if json.Unmarshal(answer, into) != nil {
			return ErrAway
		}
		return nil
	case res.StatusCode >= 400 && res.StatusCode < 500 && res.StatusCode != http.StatusTooManyRequests:
		var said struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		// Without a code it is not Heimdall that answers.
		if json.Unmarshal(answer, &said) != nil || said.Error.Code == "" {
			return ErrAway
		}
		return &Refused{said.Error.Code}
	}
	return fmt.Errorf("%w: status %d", ErrAway, res.StatusCode)
}

// For makes a credential for a run. subject is the token of its user, or the credential that the run has. Without the right
// to tell Saga it is one for the model alone.
func (h *Heimdall) For(ctx context.Context, run, subject string) (Credential, error) {
	c, err := h.with(ctx, run, subject, scopes)
	var refused *Refused
	if errors.As(err, &refused) && refused.Code == "forbidden" {
		return h.with(ctx, run, subject, scopes[:1])
	}
	return c, err
}

func (h *Heimdall) with(ctx context.Context, run, subject string, scopes []string) (Credential, error) {
	asked := time.Now()
	var got struct {
		Token   string `json:"token"`
		Seconds int    `json:"expires_in"`
	}
	err := h.call(ctx, http.MethodPost, "", map[string]any{"run": run, "scopes": scopes, "minutes": minutes, "subject_token": subject}, &got)
	if err == nil && (got.Token == "" || got.Seconds <= 0) {
		err = ErrAway
	}
	if err != nil {
		return Credential{}, err
	}
	return Credential{Token: got.Token, Ends: asked.Add(time.Duration(got.Seconds) * time.Second)}, nil
}

// End ends every credential of a run.
func (h *Heimdall) End(ctx context.Context, run string) error {
	return h.call(ctx, http.MethodDelete, "/"+url.PathEscape(run), nil, nil)
}
