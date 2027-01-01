package runs

import (
	"context"
	"errors"
	"time"

	"github.com/iRavenIO/odin/pkg/rq"
)

// Origin is why a program started a run. Product is never what the caller says: see the setting sleipnir.origin.clients.
type Origin struct{ Product, ID string }

const (
	originRun    = "run"
	originClosed = "closed"
	// originKept is how long a closed origin is known. A create refuses an older one by the time in its id.
	originKept = 30 * 24 * time.Hour
)

// ErrOrigin says that the origin has a row already.
var ErrOrigin = errors.New("the origin is taken")

// MakeForOrigin is MakeForClient for a run with an origin. Both rows are written, or none and it gives ErrOrigin.
func (t *Table) MakeForOrigin(ctx context.Context, id, client, sealedKey string, ceiling int64, o Origin) error {
	now := t.now()
	_, err := t.DB.Exec(ctx,
		rq.Stmt{SQL: "INSERT INTO sleipnir_origins (product, id, run_id, state, tenant_id, created_at) VALUES (?, ?, ?, ?, ?, ?)",
			Args: []any{o.Product, o.ID, id, originRun, t.Tenant, now}},
		rq.Stmt{SQL: insertRun, Args: []any{id, OwnerClient, client, ceiling, o.ID, beingMade, Queued, sealedKey, t.Tenant, now, now}})
	if rq.IsConstraint(err) {
		return ErrOrigin
	}
	return err
}

// Started is what is known of an origin.
type Started struct {
	Run              string
	Closed           bool   // no create gives a run
	Making           bool   // the create of Run has not come to its end
	Owner, SealedKey string // of Run, while it is there
}

// Origin reads an origin. Without a row it gives not_found.
func (t *Table) Origin(ctx context.Context, o Origin) (s Started, err error) {
	var state, phase string
	err = t.DB.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: "SELECT o.state, o.run_id, COALESCE(r.phase, ''), COALESCE(r.owner_id, ''), COALESCE(r.data_key, '')" +
		" FROM sleipnir_origins o LEFT JOIN sleipnir_runs r ON r.tenant_id = o.tenant_id AND r.id = o.run_id" +
		" WHERE o.tenant_id = ? AND o.product = ? AND o.id = ?", Args: []any{t.Tenant, o.Product, o.ID}},
		&state, &s.Run, &phase, &s.Owner, &s.SealedKey)
	s.Making = state == originRun && phase == beingMade
	// A run that somebody removes right now counts as removed.
	s.Closed = state == originClosed || phase != beingMade && phase != open
	return s, err
}

// CloseOrigin makes sure that no create gives a run for this origin any more, unless one has done so. A run whose create has
// not come to its end is taken away. Its objects are left for the caller, who finishes the removal.
func (t *Table) CloseOrigin(ctx context.Context, o Origin) (Started, error) {
	now := t.now()
	ends := now + originKept.Milliseconds()
	const this = " tenant_id = ? AND product = ? AND id = ? AND state = ?"
	of := []any{t.Tenant, o.Product, o.ID, originRun}
	if _, err := t.DB.Exec(ctx,
		rq.Stmt{SQL: "INSERT INTO sleipnir_origins (product, id, run_id, state, ends_at, tenant_id, created_at) VALUES (?, ?, '', ?, ?, ?, ?)" +
			" ON CONFLICT(tenant_id, product, id) DO NOTHING", Args: []any{o.Product, o.ID, originClosed, ends, t.Tenant, now}},
		rq.Stmt{SQL: "UPDATE sleipnir_runs SET phase = ?, updated_at = ? WHERE tenant_id = ? AND phase = ?" +
			" AND id = (SELECT run_id FROM sleipnir_origins WHERE" + this + ")", Args: append([]any{beingRemoved, now, t.Tenant, beingMade}, of...)},
		rq.Stmt{SQL: "UPDATE sleipnir_origins SET state = ?, ends_at = ? WHERE" + this +
			" AND NOT EXISTS (SELECT 1 FROM sleipnir_runs r WHERE r.tenant_id = sleipnir_origins.tenant_id AND r.id = run_id AND r.phase = ?)",
			Args: append(append([]any{originClosed, ends}, of...), open)}); err != nil {
		return Started{}, err
	}
	return t.Origin(ctx, o)
}

// closeOf closes the origin of a run that is removed.
func (t *Table) closeOf(run string) rq.Stmt {
	return rq.Stmt{SQL: "UPDATE sleipnir_origins SET state = ?, run_id = '', ends_at = CASE ends_at WHEN 0 THEN ? ELSE ends_at END" +
		" WHERE tenant_id = ? AND run_id = ?", Args: []any{originClosed, t.now() + originKept.Milliseconds(), t.Tenant, run}}
}

// forgetOrigins deletes what is over.
func (t *Table) forgetOrigins(ctx context.Context) error {
	_, err := t.DB.Exec(ctx, rq.Stmt{SQL: "DELETE FROM sleipnir_origins WHERE tenant_id = ? AND ends_at > 0 AND ends_at < ?", Args: []any{t.Tenant, t.now()}})
	return err
}
