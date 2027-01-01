package work

import (
	"context"
	"errors"
	"time"

	"github.com/iRavenIO/odin/pkg/logx"

	"github.com/iRavenIO/sleipnir/internal/cred"
	"github.com/iRavenIO/sleipnir/internal/runs"
)

// waitFor is how long a run without a credential stays away from the workers if nobody sends anything.
const waitFor = 24 * time.Hour

// noCredential is how a run is left that can call nothing any more.
func noCredential(out runs.Outcome) runs.Outcome {
	out.State, out.Cause, out.Due = runs.Waiting, runs.CauseCredential, time.Now().Add(waitFor)
	return out
}

// endCredentials ends the credentials of the runs that have ended. One that cannot be ended now ends by itself within the hour.
func (w *Worker) endCredentials(ctx context.Context) {
	over, err := w.Table.Over(ctx, page)
	for _, o := range over {
		err = w.EndCredential(ctx, o.ID)
		var refused *cred.Refused
		if err != nil && !errors.Is(err, cred.ErrNoKey) && !errors.As(err, &refused) {
			logx.Event(ctx, "run.credential_not_ended", logx.ID(o.ID), logx.ErrorKind("heimdall"))
			return // the next look tries again
		}
		if err = w.Table.DropCredential(ctx, o); err != nil {
			break
		}
	}
	if err != nil && ctx.Err() == nil {
		logx.Event(ctx, "work.not_looked", logx.ErrorKind("database"))
	}
}
