package cred

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/iRavenIO/odin/pkg/logx"

	"github.com/iRavenIO/sleipnir/door"
)

const (
	// sealKey is the key of the key service for the credentials. The service that answers requests can seal with it and not
	// open, so only a worker can use one.
	sealKey = "odin-sleipnir-credentials"
	// renewIn is how long before its end a credential is renewed. A call of a model that began before the end may go on.
	renewIn = 15 * time.Minute
)

// KeyService seals and opens. *sealer.Sealer is one.
type KeyService interface {
	Seal(ctx context.Context, key string, plaintext []byte, aad string) (string, error)
	Open(ctx context.Context, key string, sealed string, aad string) ([]byte, error)
}

// Table keeps the sealed credentials. *runs.Table is one.
type Table interface {
	// Credential gives that of a run, and nothing if it has none.
	Credential(ctx context.Context, run string) (sealed string, ends time.Time, err error)
	// SetCredential replaces that of a run if the new one ends later.
	SetCredential(ctx context.Context, run, sealed string, ends time.Time) error
}

// Keeper has the credentials of all runs of an installation.
type Keeper struct {
	Heimdall Heimdall
	Keys     KeyService
	Table    Table
	Tenant   string
}

// place is what a credential belongs to. It opens for nothing else.
func (k *Keeper) place(run string) string {
	return "sleipnir_runs/" + k.Tenant + "/" + run + "/credential"
}

// Begin gives a run a credential from the token of its user, and a run that has one a new one.
func (k *Keeper) Begin(ctx context.Context, run, token string) error {
	c, err := k.Heimdall.For(ctx, run, token)
	if err != nil {
		return err
	}
	return k.keep(ctx, run, c)
}

func (k *Keeper) keep(ctx context.Context, run string, c Credential) error {
	sealed, err := k.Keys.Seal(ctx, sealKey, []byte(c.Token), k.place(run))
	if err != nil {
		return err
	}
	return k.Table.SetCredential(ctx, run, sealed, c.Ends)
}

// Ready gives ErrNoKey while the service has no key at Heimdall. Runs of clients use that key itself.
func (k *Keeper) Ready(ctx context.Context) error {
	key, err := k.Heimdall.Key(ctx)
	defer clear(key)
	if err == nil && len(key) == 0 {
		err = ErrNoKey
	}
	return err
}

// Living tells whether a run has a credential that is good for a while.
func (k *Keeper) Living(ctx context.Context, run string) (bool, error) {
	_, ends, err := k.Table.Credential(ctx, run)
	return time.Until(ends) > time.Minute, err
}

// End ends the credentials of a run.
func (k *Keeper) End(ctx context.Context, run string) error { return k.Heimdall.End(ctx, run) }

// Pass is the credential of one run while a worker holds it.
type Pass struct {
	k   *Keeper
	run string
	// Now gives the trace and the span to which a call of a model belongs. It may be nil.
	Now func() (trace, span string)
	// Tags are those of the create.
	Tags map[string]string
	// Client is set for a run of the client of a key. Such a run has no user, so it calls with the key of the service.
	Client string
	// Ceiling is the most that a run of a client may cost.
	Ceiling int64

	mu   sync.Mutex
	held Credential
}

// Pass gives the credential of a run. It is read at the first call.
func (k *Keeper) Pass(run string) *Pass { return &Pass{k: k, run: run} }

// Token gives a token that is good now, and renews it in time. ErrNone says that only the user can help.
func (p *Pass) Token(ctx context.Context) (string, error) {
	if p.Client != "" {
		key, err := p.k.Heimdall.Key(ctx)
		defer clear(key)
		if err == nil && len(key) == 0 {
			err = ErrNone
		}
		return string(key), err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Until(p.held.Ends) > renewIn {
		return p.held.Token, nil
	}
	// The user may have sent something since, and another worker may have renewed it.
	sealed, ends, err := p.k.Table.Credential(ctx, p.run)
	if err != nil {
		return p.old(err)
	}
	if sealed != "" && ends.After(p.held.Ends) {
		token, err := p.k.Keys.Open(ctx, sealKey, sealed, p.k.place(p.run))
		if err != nil {
			return p.old(err)
		}
		p.held = Credential{Token: string(token), Ends: ends}
		clear(token)
	}
	left := time.Until(p.held.Ends)
	switch {
	case left > renewIn:
		return p.held.Token, nil
	case left <= 0:
		return "", ErrNone
	}
	c, err := p.k.Heimdall.For(ctx, p.run, p.held.Token)
	var refused *Refused
	if errors.As(err, &refused) {
		logx.Event(ctx, "run.credential_not_renewed", logx.ID(p.run), logx.ErrorKind("refused"))
		return p.old(ErrNone)
	}
	if err != nil {
		return p.old(err)
	}
	p.held = c
	if err := p.k.keep(ctx, p.run, c); err != nil {
		// This worker can go on. Another one that takes the run finds the older credential.
		logx.Event(ctx, "run.credential_not_kept", logx.ID(p.run), logx.ErrorKind("store"))
	}
	return p.held.Token, nil
}

// old gives the token that the run has for as long as it is good, and then the error.
func (p *Pass) old(err error) (string, error) {
	if time.Until(p.held.Ends) > 0 {
		return p.held.Token, nil
	}
	return "", err
}

// header goes with each call of a model, and says where it belongs.
func (p *Pass) header() http.Header {
	h := http.Header{}
	h.Set("odin-tag-run", p.run)
	h.Set("odin-session-id", p.run)
	if p.Client != "" {
		h.Set("odin-tag-client", p.Client)
	}
	for name, value := range p.Tags {
		h.Set("odin-tag-"+name, value)
	}
	if p.Now != nil {
		if trace, span := p.Now(); trace != "" {
			h.Set("odin-trace-id", trace)
			h.Set("odin-parent-id", span)
		}
	}
	return h
}

// Door is a door to a model with the credential of the run. with makes the door for a token.
func (p *Pass) Door(with func(token string) door.Door) door.Door { return &passed{p, with} }

type passed struct {
	pass *Pass
	with func(token string) door.Door
}

func (d *passed) Call(ctx context.Context, req *door.Request, opt door.Options, emit func(door.Event)) (*door.Answer, error) {
	if d.pass.Client != "" && d.pass.Ceiling < 1 {
		return nil, door.ErrNoCeiling
	}
	token, err := d.pass.Token(ctx)
	if err != nil {
		return nil, err
	}
	all := opt.Header.Clone()
	if all == nil {
		all = http.Header{}
	}
	for name, values := range d.pass.header() {
		all[name] = values
	}
	opt.Header, opt.Ceiling = all, d.pass.Ceiling
	a, err := d.with(token).Call(ctx, req, opt, emit)
	// It was ended before its time: the user is suspended, or somebody ended the run at Heimdall, or the key of the service.
	if refused := (*door.Error)(nil); errors.As(err, &refused) && refused.Status == http.StatusUnauthorized {
		return nil, ErrNone
	}
	return a, err
}
