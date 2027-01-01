package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"

	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
)

const (
	// originFor is how long after the time in its id an origin can begin a run. It is shorter than a closed origin is kept,
	// so no create finds one that was forgotten.
	originFor = 8 * 24 * time.Hour
	// originAhead is how far the clock of the program may be ahead.
	originAhead = 10 * time.Minute
	// maxField is how long each text of an origin may be. They stand in one line of the log.
	maxField = 200
)

// asked is what a create asks for, as it is kept until the log has begun.
type asked struct {
	Create  loop.Create
	Servers map[string]string
	Policy  string // the document, or nothing for a run of a user
}

// product gives the name of the program whose key this is. The program never says it.
func (s *Service) product(o owner) (string, error) {
	if name := s.Defaults().Products[o.id]; o.client && name != "" {
		return name, nil
	}
	return "", errs.New("origin_not_allowed")
}

// named gives an origin of the caller by its id, and its age.
func (s *Service) named(o owner, id string) (runs.Origin, time.Duration, error) {
	at, err := ids.Time(id)
	if err != nil || len(id) > maxField {
		return runs.Origin{}, 0, httpx.Invalid("origin.id")
	}
	name, err := s.product(o)
	if err != nil {
		return runs.Origin{}, 0, err
	}
	age := s.Table.Clock.Now().Sub(at)
	if age < -originAhead {
		return runs.Origin{}, 0, errs.New("origin_too_early")
	}
	return runs.Origin{Product: name, ID: id}, age, nil
}

// origin is named for a create.
func (s *Service) origin(o owner, id string) (runs.Origin, error) {
	from, age, err := s.named(o, id)
	if err == nil && age > originFor {
		err = errs.New("origin_too_old")
	}
	return from, err
}

// began answers a create whose origin is settled.
func (s *Service) began(w http.ResponseWriter, r *http.Request, b runs.Started) error {
	if b.Closed {
		return errs.New("origin_closed")
	}
	run, err := s.Table.GetOfClient(r.Context(), b.Run)
	if errs.Is(err, "not_found") {
		return errs.New("origin_closed") // it was removed a moment ago
	}
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, show(run))
}

// createFor makes the run of an origin, or does what an earlier create has left undone. Each step can be done twice.
func (s *Service) createFor(w http.ResponseWriter, r *http.Request, o owner, from runs.Origin, ceiling int64, want asked) error {
	ctx, status := r.Context(), http.StatusOK
	id := log.NewRunID()
	sealedKey, err := s.Logs.NewKey(ctx, id)
	if err != nil {
		return err
	}
	switch err = s.Table.MakeForOrigin(ctx, id, o.id, sealedKey, ceiling, from); {
	case err == nil:
		status = http.StatusCreated
	case errors.Is(err, runs.ErrOrigin):
		there, err := s.Table.Origin(ctx, from)
		if err != nil {
			return err
		}
		if !there.Making {
			return s.began(w, r, there)
		}
		if there.Run == id {
			status = http.StatusCreated // the write was sent twice
		}
		id, sealedKey = there.Run, there.SealedKey
	default:
		return err
	}
	if err := s.beginFor(ctx, id, sealedKey, want); err != nil {
		return err
	}
	if err := s.Table.Open(ctx, id); errs.Is(err, "not_found") {
		// The run was taken away meanwhile, and what was written here can have come after that.
		ctx = context.WithoutCancel(ctx)
		if err := s.Logs.Remove(ctx, id); err != nil {
			return err
		}
		if there, err := s.Table.Origin(ctx, from); err != nil || !there.Closed {
			return errors.Join(errors.New("api: this create took too long, and its origin is free again"), err)
		}
		return errs.New("origin_closed")
	} else if err != nil {
		return err
	}
	s.wake(ctx, id)
	run, err := s.Table.GetOfClient(ctx, id)
	if err != nil {
		return err
	}
	return httpx.JSON(w, status, show(run))
}

// beginFor writes the beginning of the log as the first create of this origin has asked for it.
func (s *Service) beginFor(ctx context.Context, id, sealedKey string, want asked) error {
	want.Create.Run = id
	data, err := json.Marshal(want)
	if err != nil {
		return err
	}
	if data, err = s.Logs.First(ctx, id, sealedKey, data); err != nil {
		return err
	}
	var first asked
	if err := json.Unmarshal(data, &first); err != nil {
		return err
	}
	return s.begin(ctx, first, sealedKey)
}

// closeOrigin makes sure that no create that was sent earlier can still begin a run.
func (s *Service) closeOrigin(w http.ResponseWriter, r *http.Request) error {
	o, err := ownerOf(r, "create")
	if err != nil {
		return err
	}
	from, _, err := s.named(o, r.PathValue("id"))
	if err != nil {
		return err
	}
	ctx := r.Context()
	there, err := s.Table.CloseOrigin(ctx, from)
	if err != nil {
		return err
	}
	if !there.Closed {
		run, err := s.Table.GetOfClient(ctx, there.Run)
		if err == nil {
			shown := show(run)
			return httpx.JSON(w, http.StatusOK, map[string]any{"run": map[string]any{"id": run.ID, "state": run.State, "cause": shown["cause"]}})
		}
		if !errs.Is(err, "not_found") {
			return err
		}
	} else if there.Run != "" {
		if err := s.finishRemoval(ctx, there.Run); err != nil {
			return err
		}
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"closed": true})
}

// listOrigin gives the run of one origin, or none.
func (s *Service) listOrigin(w http.ResponseWriter, r *http.Request, o owner) error {
	from, _, err := s.named(o, r.URL.Query().Get("origin"))
	if err != nil {
		return err
	}
	items := []any{}
	there, err := s.Table.Origin(r.Context(), from)
	if err != nil && !errs.Is(err, "not_found") {
		return err
	}
	if err == nil && !there.Closed && !there.Making {
		run, err := s.Table.GetOfClient(r.Context(), there.Run)
		if err == nil {
			items = append(items, show(run))
		} else if !errs.Is(err, "not_found") {
			return err
		}
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"runs": items, "next_cursor": nil})
}
