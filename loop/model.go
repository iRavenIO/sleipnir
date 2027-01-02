package loop

import (
	"context"
	"fmt"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
)

// Current gives the model that a run asks after these entries, with its door and its window.
func Current(entries []log.Entry) log.Model {
	now := log.Model{}
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.Start:
			now = log.Model{Model: body.Model, Door: body.Door, Window: body.Window, HoldsSchema: body.HoldsSchema}
		case *log.Model:
			if !body.Ignored {
				now = log.Model{Model: body.Model, Door: body.Door, Window: body.Window, HoldsSchema: body.HoldsSchema}
			}
		}
	}
	return now
}

func isChange(e log.Entry) bool {
	body, ok := e.Body.(*log.Model)
	return ok && !body.Ignored
}

// change lets the run go on with another model. It is called between two rounds, so no call is open. What may not be is
// written down too, and changes nothing. A change to the model that the run has already is no change, and the cache of
// the provider stays.
func (r *Run) change(ctx context.Context, to *log.Model) error {
	if to.Door == "" {
		to.Door = r.now.Door
	}
	if to.Window == 0 {
		to.Window = r.now.Window
	}
	to.HoldsSchema = to.HoldsSchema || to.Model == r.now.Model && r.now.HoldsSchema
	next := log.Model{Model: to.Model, Door: to.Door, Window: to.Window, HoldsSchema: to.HoldsSchema}
	if next == r.now {
		return nil
	}
	side, err := r.doorTo(next)
	if err != nil {
		r.cfg.Report("the model stays as it is: " + err.Error())
		to.Ignored = true
		_, err := r.append(ctx, to)
		return err
	}
	later := append(r.Entries(), log.Entry{Seq: uint64(len(r.entries) + 1), Body: to})
	req, err := Messages(ctx, later, r.cfg.Store)
	if err != nil {
		return err
	}
	to.Tokens = tokens(req, later)
	if _, err := r.append(ctx, to); err != nil {
		return err
	}
	r.now, r.door = next, side
	return nil
}

func (r *Run) doorTo(next log.Model) (door.Door, error) {
	switch {
	case !r.cfg.Policy.MayUse(next.Model):
		return nil, fmt.Errorf("the policy does not allow the model %q", next.Model)
	case next.Window != 0 && next.Window < MinWindow:
		return nil, fmt.Errorf("a run needs a window of at least %d tokens, not %d", MinWindow, next.Window)
	case next.Door == r.now.Door:
		return r.door, nil
	case r.cfg.Doors == nil:
		return nil, fmt.Errorf("this program has only the door %s", r.now.Door)
	}
	return r.cfg.Doors(next.Door)
}
