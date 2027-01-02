// Package runs keeps what the service knows of each run outside its log: one row, without any content.
package runs

import (
	"context"
	"errors"
	"time"

	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/rq"
)

// The states of a run.
const (
	Queued  = "queued"
	Running = "running"
	Waiting = "waiting"
	Ended   = "ended"
)

// The phases of a row. Only an open one is shown, and only an open one is worked on.
const (
	beingMade    = "being_made"
	open         = "open"
	beingRemoved = "being_removed"
)

// The kinds of owners.
const (
	OwnerUser   = "user"
	OwnerClient = "client"
)

// makeIn is how long a create may take. A row that is older and not open comes from one that broke off.
const makeIn = time.Hour

// Run is a row.
type Run struct {
	ID, Owner, OwnerKind, State, Cause string
	Origin                             string // the id of its origin, or nothing
	Turns, ModelCalls, ToolUses        int64
	Outcome, Value                     string // what a run with a form has handed in, and the digest of it
	Tries                              int64
	Ceiling                            int64 // in credits: what a run of a client may cost, and 0 for that of a user
	CreatedAt, UpdatedAt               time.Time
	EndedAt                            time.Time // zero while the run has not ended
}

// Table is the table of the runs of one tenant.
type Table struct {
	DB     *rq.DB
	Tenant string
	Clock  clock.Clock
}

func (t *Table) now() int64 { return t.Clock.Now().UnixMilli() }

const insertRun = "INSERT INTO sleipnir_runs (id, owner_kind, owner_id, ceiling_credits, origin_id, phase, state, data_key, unsafe_seq, tenant_id, created_at, updated_at)" +
	" VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)"

// Make writes the row of a run of a user whose log does not exist yet. Nobody sees it before Open. The keeper of the log
// (Last) knows the run from here on.
func (t *Table) Make(ctx context.Context, id, user, sealedKey string) error {
	return t.make(ctx, id, OwnerUser, user, sealedKey, 0)
}

// MakeForClient is Make for the client of a key. ceiling is the most that the run may cost, in credits.
func (t *Table) MakeForClient(ctx context.Context, id, client, sealedKey string, ceiling int64) error {
	return t.make(ctx, id, OwnerClient, client, sealedKey, ceiling)
}

func (t *Table) make(ctx context.Context, id, kind, owner, sealedKey string, ceiling int64) error {
	now := t.now()
	insert := rq.Stmt{SQL: insertRun + " ON CONFLICT(tenant_id, id) DO NOTHING",
		Args: []any{id, kind, owner, ceiling, "", beingMade, Queued, sealedKey, t.Tenant, now, now}}
	_, err := t.DB.Exec(ctx, append([]rq.Stmt{insert}, once.Made(ctx, id)...)...)
	return err
}

// Open shows the run and gives it to the workers. It gives not_found when somebody removes it already.
func (t *Table) Open(ctx context.Context, id string) error {
	if _, err := t.DB.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET phase = ?, updated_at = ? WHERE tenant_id = ? AND id = ? AND phase = ?",
		Args: []any{open, t.now(), t.Tenant, id, beingMade}}); err != nil {
		return err
	}
	// Not the number of rows: a write may be sent twice, and the second one changes none.
	phase, err := t.phase(ctx, id)
	if err == nil && phase != open {
		return errs.New("not_found")
	}
	return err
}

func (t *Table) phase(ctx context.Context, id string) (phase string, err error) {
	err = t.DB.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: "SELECT phase FROM sleipnir_runs WHERE tenant_id = ? AND id = ?",
		Args: []any{t.Tenant, id}}, &phase)
	return phase, err
}

// Key gives the sealed data key of a run of this owner, in whatever phase it is.
func (t *Table) Key(ctx context.Context, id, owner string) (sealed string, err error) {
	err = t.DB.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: "SELECT data_key FROM sleipnir_runs WHERE tenant_id = ? AND id = ? AND owner_id = ?",
		Args: []any{t.Tenant, id, owner}}, &sealed)
	return sealed, err
}

const columns = "id, owner_id, owner_kind, ceiling_credits, origin_id, state, cause, turns, model_calls, tool_calls, created_at, updated_at, ended_at, outcome, outcome_blob, tries"

func (t *Table) read(rows *rq.Rows) ([]Run, error) {
	out := []Run{}
	for rows.Next() {
		var r Run
		var created, updated, ended int64
		if err := rows.Scan(&r.ID, &r.Owner, &r.OwnerKind, &r.Ceiling, &r.Origin, &r.State, &r.Cause, &r.Turns, &r.ModelCalls, &r.ToolUses, &created, &updated, &ended, &r.Outcome, &r.Value, &r.Tries); err != nil {
			return nil, err
		}
		r.CreatedAt, r.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
		if ended > 0 {
			r.EndedAt = time.UnixMilli(ended).UTC()
		}
		out = append(out, r)
	}
	return out, nil
}

// Get gives a run of this owner. Another owner's run is not_found.
func (t *Table) Get(ctx context.Context, id, owner string) (Run, error) {
	return t.one(ctx, id, "owner_id", owner)
}

// GetOfClient gives a run of any client. The run of a user is not_found.
func (t *Table) GetOfClient(ctx context.Context, id string) (Run, error) {
	return t.one(ctx, id, "owner_kind", OwnerClient)
}

func (t *Table) one(ctx context.Context, id, column, value string) (Run, error) {
	rows, err := t.DB.Query(ctx, rq.Weak, rq.Stmt{SQL: "SELECT " + columns + " FROM sleipnir_runs WHERE tenant_id = ? AND id = ? AND " + column + " = ? AND phase = ?",
		Args: []any{t.Tenant, id, value, open}})
	if err != nil {
		return Run{}, err
	}
	found, err := t.read(rows)
	if err != nil {
		return Run{}, err
	}
	if len(found) == 0 {
		return Run{}, errs.New("not_found")
	}
	return found[0], nil
}

// List gives runs of this owner, the newest first, that are older than the run before. Without before it begins at the
// newest.
func (t *Table) List(ctx context.Context, owner, before string, limit int) ([]Run, error) {
	return t.list(ctx, "owner_id", owner, before, limit)
}

// ListOfClients is List for the runs of all clients.
func (t *Table) ListOfClients(ctx context.Context, before string, limit int) ([]Run, error) {
	return t.list(ctx, "owner_kind", OwnerClient, before, limit)
}

func (t *Table) list(ctx context.Context, column, value, before string, limit int) ([]Run, error) {
	sql, args := "SELECT "+columns+" FROM sleipnir_runs WHERE tenant_id = ? AND "+column+" = ? AND phase = ?", []any{t.Tenant, value, open}
	if before != "" {
		sql, args = sql+" AND id < ?", append(args, before)
	}
	// Not from any node: whoever has just made a run looks for it here.
	rows, err := t.DB.Query(ctx, rq.Weak, rq.Stmt{SQL: sql + " ORDER BY id DESC LIMIT ?", Args: append(args, limit)})
	if err != nil {
		return nil, err
	}
	return t.read(rows)
}

// Of gives up to 100 runs of a user by their ids, from the one after the id after, in whatever phase they are.
func (t *Table) Of(ctx context.Context, user, after string) ([]string, error) {
	rows, err := t.DB.Query(ctx, rq.Weak, rq.Stmt{SQL: "SELECT id FROM sleipnir_runs WHERE tenant_id = ? AND owner_id = ? AND id > ? ORDER BY id LIMIT 100",
		Args: []any{t.Tenant, user, after}})
	if err != nil {
		return nil, err
	}
	return firsts(rows)
}

func firsts(rows *rq.Rows) (out []string, err error) {
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

// ErrActive says that a worker holds the run.
var ErrActive = errors.New("the run is at work")

// BeginRemoval takes a run of this owner away from everybody. From then on no worker takes it. It can be called again until
// Removed.
func (t *Table) BeginRemoval(ctx context.Context, id, owner string) error {
	if _, err := t.DB.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET phase = ?, updated_at = ?" +
		" WHERE tenant_id = ? AND id = ? AND owner_id = ? AND phase = ? AND state <> ?",
		Args: []any{beingRemoved, t.now(), t.Tenant, id, owner, open, Running}}); err != nil {
		return err
	}
	var phase string
	if err := t.DB.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: "SELECT phase FROM sleipnir_runs WHERE tenant_id = ? AND id = ? AND owner_id = ?",
		Args: []any{t.Tenant, id, owner}}, &phase); err != nil {
		return err
	}
	switch phase {
	case beingRemoved:
		return nil
	case open:
		return ErrActive
	}
	return errs.New("not_found") // a create is at work on it, and nobody has seen it
}

// Removed deletes the row, once nothing else is left of the run.
func (t *Table) Removed(ctx context.Context, id string) error {
	_, err := t.DB.Exec(ctx, t.closeOf(id), rq.Stmt{SQL: "DELETE FROM sleipnir_runs WHERE tenant_id = ? AND id = ? AND phase = ?",
		Args: []any{t.Tenant, id, beingRemoved}})
	return err
}

// Leftover gives runs that a removal or a create has left behind when it broke off, and makes sure that no create goes on
// with one of them.
func (t *Table) Leftover(ctx context.Context) ([]string, error) {
	if err := t.forgetOrigins(ctx); err != nil {
		return nil, err
	}
	old := t.now() - makeIn.Milliseconds()
	// The origin of a create that broke off is free again. No run came of it, and that create can no longer open its own.
	free := rq.Stmt{SQL: "DELETE FROM sleipnir_origins WHERE tenant_id = ? AND state = ? AND run_id IN" +
		" (SELECT id FROM sleipnir_runs WHERE tenant_id = ? AND phase = ? AND created_at < ?)", Args: []any{t.Tenant, originRun, t.Tenant, beingMade, old}}
	if _, err := t.DB.Exec(ctx, free, rq.Stmt{SQL: "UPDATE sleipnir_runs SET phase = ? WHERE tenant_id = ? AND phase = ? AND created_at < ?",
		Args: []any{beingRemoved, t.Tenant, beingMade, old}}); err != nil {
		return nil, err
	}
	rows, err := t.DB.Query(ctx, rq.Weak, rq.Stmt{SQL: "SELECT id FROM sleipnir_runs WHERE tenant_id = ? AND phase = ? ORDER BY id LIMIT 100",
		Args: []any{t.Tenant, beingRemoved}})
	if err != nil {
		return nil, err
	}
	return firsts(rows)
}
