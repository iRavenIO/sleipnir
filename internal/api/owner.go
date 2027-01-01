package api

import (
	"net/http"
	"slices"
	"strings"

	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/sleipnir/internal/runs"
)

const (
	// ScopeClient is the scope of a key that makes runs for its own client, which are nobody's.
	ScopeClient = "sleipnir.run"
	// ReadAll lets a person read, stop and delete the runs of clients. No key holds it.
	ReadAll = "sleipnir.run.read_all"
)

func init() {
	for _, role := range []string{"owner", "admin"} {
		authz.RegisterRole(role, ReadAll)
	}
}

// owner is whose runs a request is about: a user, or the client of a key.
type owner struct {
	id     string
	client bool
}

// ownerOf judges the caller. what is the permission for the own runs of a user, without sleipnir.run.
func ownerOf(r *http.Request, what string) (owner, error) {
	c := credential.From(r.Context())
	switch {
	case c.App: // an application has no scope of Sleipnir
	case c.Kind == credential.Key && c.User == "":
		if c.Client != "" && slices.Contains(c.Scopes, ScopeClient) {
			return owner{c.Client, true}, nil
		}
	case c.Kind == credential.Key && !slices.Contains(c.Scopes, "sleipnir.run."+what): // ScopeClient acts for nobody
	case c.User != "":
		return owner{id: c.User}, nil
	}
	return owner{}, errs.New("forbidden")
}

// readsAll tells whether the caller is a person who may see the runs of clients.
func readsAll(r *http.Request) bool {
	c := credential.From(r.Context())
	return c.Kind == credential.User && authz.Holds(c, ReadAll)
}

// find gives the run in the address if it is the caller's. With clients also that of a client, to a person who may see it.
func (s *Service) find(r *http.Request, what string, clients bool) (runs.Run, error) {
	owner, err := ownerOf(r, what)
	if err != nil {
		return runs.Run{}, err
	}
	id, err := runID(r)
	if err != nil {
		return runs.Run{}, err
	}
	run, err := s.Table.Get(r.Context(), id, owner.id)
	if clients && errs.Is(err, "not_found") && readsAll(r) {
		return s.Table.GetOfClient(r.Context(), id)
	}
	return run, err
}

// ofClient is what a create for a client has to say, and one for a user may not.
type ofClient struct {
	Model   string `json:"model"`
	Ceiling int64  `json:"ceiling_credits"`
}

// wrong names the first field that does not fit. Nobody is at the screen of such a run, so nothing about it is left to a setting.
func (o ofClient) wrong(client bool, instructions string, l limits) string {
	if !client {
		switch {
		case o.Model != "":
			return "model"
		case o.Ceiling != 0:
			return "ceiling_credits"
		}
		return ""
	}
	switch {
	case strings.TrimSpace(instructions) == "":
		return "instructions"
	case o.Model == "" || len(o.Model) > 200:
		return "model"
	case l.Turns == nil:
		return "limits.turns"
	case l.Minutes == nil:
		return "limits.minutes"
	case l.ModelCalls == nil:
		return "limits.model_calls"
	case o.Ceiling < 1:
		return "ceiling_credits"
	}
	return ""
}
