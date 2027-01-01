package app

import (
	"context"
	"errors"
	"sync"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"

	"github.com/iRavenIO/sleipnir/log/objstore"
)

const objectStore = "odin.resource.object_store."

// objects is the part of the service in the object store that the settings name now. A changed setting is followed
// without a restart.
type objects struct {
	open func(ctx context.Context) (objstore.Objects, error)

	mu    sync.Mutex
	store objstore.Objects // nil until it was opened and has proved that it can hold a log
}

func (p *program) newObjects() *objects {
	o := &objects{open: p.openObjects}
	for _, name := range []string{"endpoint", "region", "bucket", "access_key", "secret_key", "path_style"} {
		p.settings.OnChange(objectStore+name, func() { go o.forget() })
	}
	return o
}

func (o *objects) forget() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.store = nil
}

func (o *objects) get(ctx context.Context) (objstore.Objects, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.store != nil {
		return o.store, nil
	}
	store, err := o.open(ctx)
	if err != nil {
		return nil, err
	}
	if err := objstore.Prove(ctx, store, ""); err != nil {
		kind := logx.Word("no_answer")
		if errors.Is(err, objstore.ErrNoCondition) {
			kind = "overwrites"
		}
		logx.Event(ctx, "object_store.not_ready", logx.ErrorKind(kind))
		return nil, errs.New("store_unavailable")
	}
	o.store = store
	return store, nil
}

func (o *objects) ready(ctx context.Context) bool {
	_, err := o.get(ctx)
	return err == nil
}

func (p *program) openObjects(ctx context.Context) (objstore.Objects, error) {
	secret, err := p.settings.Secret(ctx, objectStore+"secret_key")
	if err != nil {
		return nil, err
	}
	defer clear(secret)
	text := func(name string) string { return p.settings.Text(objectStore + name) }
	store, err := blob.Open(blob.Config{Endpoint: text("endpoint"), Region: text("region"), Bucket: text("bucket"),
		AccessKey: text("access_key"), SecretKey: string(secret), VirtualHost: !p.settings.Bool(objectStore + "path_style"),
		Tenant: p.tenant, Product: product})
	if err != nil {
		logx.Event(ctx, "object_store.not_ready", logx.ErrorKind("settings"))
		return nil, errs.New("store_unavailable")
	}
	return store, nil
}
