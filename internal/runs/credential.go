package runs

import (
	"context"
	"time"

	"github.com/iRavenIO/odin/pkg/rq"
)

// Credential gives the sealed credential of a run and when it ends. Both are empty for a run that has none.
func (t *Table) Credential(ctx context.Context, id string) (sealed string, ends time.Time, err error) {
	var at int64
	err = t.DB.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: "SELECT credential, credential_ends FROM sleipnir_runs WHERE tenant_id = ? AND id = ?",
		Args: []any{t.Tenant, id}}, &sealed, &at)
	if at > 0 {
		ends = time.UnixMilli(at)
	}
	return sealed, ends, err
}

// SetCredential replaces the credential of a run if the new one ends later. Its user and a worker can come with one at once.
func (t *Table) SetCredential(ctx context.Context, id, sealed string, ends time.Time) error {
	_, err := t.DB.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET credential = ?, credential_ends = ? WHERE tenant_id = ? AND id = ? AND credential_ends < ?",
		Args: []any{sealed, ends.UnixMilli(), t.Tenant, id, ends.UnixMilli()}})
	return err
}

// Over is a run that has ended and still has a credential.
type Over struct {
	ID    string
	Ended int64
}

// overFor is how long a run must have ended before its credential is ended too. Most people answer at once or not at all,
// and a run that goes on meanwhile keeps it.
const overFor = time.Minute

// Over gives such runs, the oldest first.
func (t *Table) Over(ctx context.Context, limit int) (out []Over, err error) {
	rows, err := t.DB.Query(ctx, rq.Weak, rq.Stmt{SQL: "SELECT id, ended_at FROM sleipnir_runs WHERE tenant_id = ? AND credential <> ''" +
		" AND state = ? AND ended_at <= ? ORDER BY ended_at LIMIT ?", Args: []any{t.Tenant, Ended, t.now() - overFor.Milliseconds(), limit}})
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var o Over
		if err := rows.Scan(&o.ID, &o.Ended); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// DropCredential forgets the credential of such a run, unless the run goes on again.
func (t *Table) DropCredential(ctx context.Context, o Over) error {
	_, err := t.DB.Exec(ctx, rq.Stmt{SQL: "UPDATE sleipnir_runs SET credential = '', credential_ends = 0 WHERE tenant_id = ? AND id = ? AND state = ? AND ended_at = ?",
		Args: []any{t.Tenant, o.ID, Ended, o.Ended}})
	return err
}
