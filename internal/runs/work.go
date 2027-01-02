package runs

import (
	"context"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/rq"

	"github.com/iRavenIO/sleipnir/log"
)

// What a worker reads and writes.

var _ log.HeadKeeper = (*Table)(nil)

func (t *Table) ids(ctx context.Context, where string, args ...any) ([]string, error) {
	rows, err := t.DB.Query(ctx, rq.Weak, rq.Stmt{SQL: "SELECT id FROM sleipnir_runs WHERE tenant_id = ? AND phase = ? AND " + where +
		" ORDER BY id LIMIT ?", Args: append([]any{t.Tenant, open}, args...)})
	if err != nil {
		return nil, err
	}
	return firsts(rows)
}

// Due gives runs that wait for a worker, the oldest first.
func (t *Table) Due(ctx context.Context, limit int) ([]string, error) {
	return t.ids(ctx, "state IN (?, ?) AND due_at <= ?", Queued, Waiting, t.now(), limit)
}

// Begun gives runs that a worker has taken, by their ids, from the one after the id after. Some may have lost their
// worker.
func (t *Table) Begun(ctx context.Context, after string, limit int) ([]string, error) {
	return t.ids(ctx, "state = ? AND id > ?", Running, after, limit)
}

// Taken is what a worker needs of a run that it took.
type Taken struct {
	User, Key string
	// Kind is OwnerUser or OwnerClient, and then User is the client and Ceiling the most that the run may cost.
	Kind    string
	Ceiling int64
	// Seq is the last entry whose events the queue has.
	Seq uint64
	// Told is how often a person had sent something when the run was taken.
	Told int64
	// RestoredBefore is the time that an administrator gave with Restored.
	RestoredBefore time.Time
}

// Take gives a run to a holder, also one that another worker had. The caller has its lease. ok is false for a run that
// has ended or is gone.
func (t *Table) Take(ctx context.Context, id, holder string) (got Taken, ok bool, err error) {
	if _, err := t.DB.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET state = ?, holder = ?, due_at = 0, updated_at = ?" +
		" WHERE tenant_id = ? AND id = ? AND phase = ? AND state IN (?, ?, ?)",
		Args: []any{Running, holder, t.now(), t.Tenant, id, open, Queued, Waiting, Running}}); err != nil {
		return got, false, err
	}
	// Not the number of rows, as in Open.
	var restored, seq int64
	err = t.DB.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: "SELECT owner_id, owner_kind, ceiling_credits, data_key, told, told_seq," +
		" COALESCE((SELECT restored_at FROM sleipnir_restored WHERE tenant_id = r.tenant_id), 0)" +
		" FROM sleipnir_runs r WHERE tenant_id = ? AND id = ? AND phase = ? AND state = ? AND holder = ?",
		Args: []any{t.Tenant, id, open, Running, holder}}, &got.User, &got.Kind, &got.Ceiling, &got.Key, &got.Told, &seq, &restored)
	if errs.Is(err, "not_found") {
		return got, false, nil
	}
	got.Seq = uint64(seq)
	if restored > 0 {
		got.RestoredBefore = time.UnixMilli(restored)
	}
	return got, err == nil, err
}

// CauseCredential is why a run waits whose credential has ended. It goes on when its user sends something.
const CauseCredential = "credential"

// Outcome is how a holder leaves a run.
type Outcome struct {
	State, Cause string
	// Due is when a worker may take the run again. Zero is at once.
	Due                         time.Time
	Turns, ModelCalls, ToolUses int
	// Handed is what a run with a form has handed in: form or cannot. Value is the digest of it.
	Handed, Value string
	Tries         int
}

// Settle writes the outcome, if the run still belongs to the holder. It can be called again after an error.
//
// A run that ends or waits is not left when a person has sent something since the holder knew of told. Then more is the
// new number, and the holder has to look again.
func (t *Table) Settle(ctx context.Context, id, holder string, told int64, o Outcome) (more int64, err error) {
	now := t.now()
	var due, ended int64
	if !o.Due.IsZero() {
		due = o.Due.UnixMilli()
	}
	if o.State == Ended {
		ended = now
	}
	// A run that was given back before its log could be read has no counts to tell.
	if _, err := t.DB.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET state = ?, cause = ?, due_at = ?, ended_at = ?, updated_at = ?, holder = '', untold = holder," +
		" outcome = ?, outcome_blob = ?, tries = ?, turns = MAX(turns, ?), model_calls = MAX(model_calls, ?), tool_calls = MAX(tool_calls, ?)" +
		" WHERE tenant_id = ? AND id = ? AND phase = ? AND state = ? AND holder = ? AND (told = ? OR ? = ?)",
		Args: []any{o.State, o.Cause, due, ended, now, o.Handed, o.Value, o.Tries, o.Turns, o.ModelCalls, o.ToolUses, t.Tenant, id, open, Running, holder,
			told, o.State, Queued}}); err != nil {
		return 0, err
	}
	err = t.DB.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: "SELECT told FROM sleipnir_runs WHERE tenant_id = ? AND id = ? AND state = ? AND holder = ?",
		Args: []any{t.Tenant, id, Running, holder}}, &more)
	if errs.Is(err, "not_found") {
		return 0, nil
	}
	return more, err
}

// Tell notes that something waits in the inbox of a run. A run that has ended goes back to the workers, and so does one
// that waits for an answer if answered is set. Whatever comes, a run that waits for its credential goes on: see CauseCredential.
func (t *Table) Tell(ctx context.Context, id string, answered bool) error {
	waiting := Ended
	if answered {
		waiting = Waiting
	}
	_, err := t.DB.Exec(ctx,
		rq.Stmt{SQL: "UPDATE sleipnir_runs SET told = told + 1 WHERE tenant_id = ? AND id = ? AND phase = ?", Args: []any{t.Tenant, id, open}},
		rq.Stmt{SQL: "UPDATE sleipnir_runs SET state = ?, cause = '', due_at = 0, ended_at = 0, outcome = '', outcome_blob = '', tries = 0, updated_at = ?" +
			" WHERE tenant_id = ? AND id = ? AND phase = ? AND (state IN (?, ?) OR state = ? AND cause = ?)",
			Args: []any{Queued, t.now(), t.Tenant, id, open, Ended, waiting, Waiting, CauseCredential}})
	if err != nil {
		return err
	}
	phase, err := t.phase(ctx, id)
	if err == nil && phase != open {
		return errs.New("not_found")
	}
	return err
}

// Untold is a run whose holder has left it before it was known that the queue has all of its events.
type Untold struct {
	ID, User, Kind, Key, Holder string
	Seq                         uint64 // the last entry whose events the queue has
}

// untoldFor is how long a holder has to send the events itself.
const untoldFor = 10 * time.Second

// Untold gives such runs, the oldest first.
func (t *Table) Untold(ctx context.Context, limit int) (out []Untold, err error) {
	rows, err := t.DB.Query(ctx, rq.Weak, rq.Stmt{SQL: "SELECT id, owner_id, owner_kind, data_key, untold, told_seq FROM sleipnir_runs" +
		" WHERE tenant_id = ? AND phase = ? AND untold <> '' AND updated_at <= ? ORDER BY updated_at LIMIT ?",
		Args: []any{t.Tenant, open, t.now() - untoldFor.Milliseconds(), limit}})
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			u   Untold
			seq int64
		)
		if err := rows.Scan(&u.ID, &u.User, &u.Kind, &u.Key, &u.Holder, &seq); err != nil {
			return nil, err
		}
		u.Seq = uint64(seq)
		out = append(out, u)
	}
	return out, nil
}

// Told says that the queue has the events of a run up to seq. The run stays untold if another holder has left it since.
func (t *Table) Told(ctx context.Context, id, holder string, seq uint64) error {
	_, err := t.DB.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET told_seq = MAX(told_seq, ?), untold = CASE untold WHEN ? THEN '' ELSE untold END" +
		" WHERE tenant_id = ? AND id = ?", Args: []any{int64(seq), holder, t.Tenant, id}})
	return err
}

// Note raises the number that is kept of the log of a run. While the database is away it fails, and then no call runs
// that must not run twice.
func (t *Table) Note(ctx context.Context, run string, seq uint64) error {
	_, err := t.DB.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET unsafe_seq = ? WHERE tenant_id = ? AND id = ?" +
		" AND (unsafe_seq IS NULL OR unsafe_seq < ?)", Args: []any{int64(seq), t.Tenant, run, int64(seq)}})
	return err
}

// Last gives the number that is kept.
func (t *Table) Last(ctx context.Context, run string) (uint64, bool, error) {
	var seq *int64
	err := t.DB.QueryOne(ctx, rq.Strong, rq.Stmt{SQL: "SELECT unsafe_seq FROM sleipnir_runs WHERE tenant_id = ? AND id = ?",
		Args: []any{t.Tenant, run}}, &seq)
	if err != nil || seq == nil {
		if errs.Is(err, "not_found") {
			err = nil
		}
		return 0, false, err
	}
	return uint64(*seq), true, nil
}

// Restored says that the stores were put back from a copy at this time. An earlier time than the one that is kept changes
// nothing.
func (t *Table) Restored(ctx context.Context, at time.Time) error {
	_, err := t.DB.Exec(ctx, rq.Stmt{SQL: "INSERT INTO sleipnir_restored (tenant_id, restored_at) VALUES (?, ?)" +
		" ON CONFLICT(tenant_id) DO UPDATE SET restored_at = MAX(restored_at, excluded.restored_at)", Args: []any{t.Tenant, at.UnixMilli()}})
	return err
}
