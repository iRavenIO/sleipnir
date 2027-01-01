package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"

	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/log"
)

// The event with which Heimdall says that a user is gone, and the name under which this service hears it.
const (
	UserDeleted = "odin.heimdall.user.deleted"
	Listening   = "sleipnir-api-users"
)

const (
	// removeFor is how long one look at the runs of a deleted user may take.
	removeFor = 30 * time.Second
	// againIn is when the next look comes, while a run is still at work.
	againIn = 5 * time.Second
)

// RemoveUser takes the event that a user is deleted. It stops the runs of that user that are at work, and removes all of
// them with their logs. It gives 0 when none is left, and else when it has to be called again.
func (s *Service) RemoveUser(ctx context.Context, m queue.Message) time.Duration {
	var body struct {
		User string `json:"user"`
	}
	if json.Unmarshal(m.Data, &body) != nil || body.User == "" {
		logx.Event(ctx, "user.event_not_read")
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, removeFor)
	defer cancel()
	left, err := s.removeUser(ctx, body.User, log.ItemPrefix+strings.TrimPrefix(m.ID, "evt_"))
	switch {
	case err != nil:
		logx.Event(ctx, "user.runs_not_removed", logx.ErrorKind("store"))
		return againIn
	case left:
		return againIn
	}
	return 0
}

// removeUser goes once over the runs of a user. item is the id of the stop in the inbox of a run, the same each time.
func (s *Service) removeUser(ctx context.Context, user, item string) (left bool, err error) {
	after := ""
	for {
		ids, err := s.Table.Of(ctx, user, after)
		if err != nil {
			return true, err
		}
		if len(ids) == 0 {
			return left, nil
		}
		for _, id := range ids {
			err := s.Table.BeginRemoval(ctx, id, user)
			switch {
			case err == nil:
				if err = s.finishRemoval(ctx, id); err != nil {
					return true, err
				}
			case errors.Is(err, runs.ErrActive):
				left = true
				if err := s.stop(ctx, id, user, item); err != nil && !errs.Is(err, "not_found") {
					return true, err
				}
			case errs.Is(err, "not_found"):
				left = true // a create is at work on it. It fails soon, or the sweep removes the row
			default:
				return true, err
			}
		}
		after = ids[len(ids)-1]
	}
}

// stop tells the holder of a run to end it.
func (s *Service) stop(ctx context.Context, id, user, item string) error {
	if log.CheckItemID(item) != nil {
		item = log.NewItemID()
	}
	key, err := s.Table.Key(ctx, id, user)
	if err != nil {
		return err
	}
	store, err := s.Logs.Open(ctx, id, key)
	if err != nil {
		return err
	}
	return s.put(ctx, runs.Run{ID: id, Owner: user}, store, item, &log.Signal{Signal: log.SignalStop, Who: user})
}
