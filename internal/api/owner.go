package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool/form"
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

// inForm is what a create says of the result that it wants.
type inForm struct {
	Form     json.RawMessage `json:"form"`
	Facts    json.RawMessage `json:"facts"`
	OnlyForm bool            `json:"only_form"`
}

// maxFacts is how many characters the facts may have.
const maxFacts = 40_000

// wrong names the first field that does not fit. tools is how many tools the create names.
func (f inForm) wrong(tools int) string {
	if f.Form != nil {
		if _, err := form.Read(f.Form); err != nil {
			return "form"
		}
	}
	switch {
	case utf8.RuneCount(f.Facts) > maxFacts:
		return "facts"
	case f.OnlyForm && f.Form == nil:
		return "only_form"
	case f.OnlyForm && tools > 0: // such a run reaches nothing
		return "tools"
	}
	return ""
}

// ofClient is what a create for a client has to say, and one for a user may not.
type ofClient struct {
	Model   string            `json:"model"`
	Ceiling int64             `json:"ceiling_credits"`
	Origin  *log.Origin       `json:"origin"`
	Present *bool             `json:"present"`
	Marked  bool              `json:"marked"`
	Tags    map[string]string `json:"tags"`
}

// tags are the names that a create may use, and tagged is what each may hold. It goes into a header.
var (
	tags   = []string{"schedule", "hook"}
	tagged = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
)

// wrong names the first field that does not fit. Nobody is at the screen of such a run, so nothing about it is left to a setting.
func (o ofClient) wrong(client bool, instructions string, l limits) string {
	if !client {
		switch {
		case o.Model != "":
			return "model"
		case o.Ceiling != 0:
			return "ceiling_credits"
		case o.Origin != nil:
			return "origin"
		case o.Present != nil:
			return "present"
		case o.Marked:
			return "marked"
		case o.Tags != nil:
			return "tags"
		}
		return ""
	}
	for name, value := range o.Tags {
		if !slices.Contains(tags, name) || !tagged.MatchString(value) {
			return "tags"
		}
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
	case o.Origin != nil && max(len(o.Origin.Schedule), len(o.Origin.ConfirmedBy), len(o.Origin.WhatSHA256)) > maxField:
		return "origin"
	case o.Present != nil && *o.Present: // a key is nobody
		return "present"
	}
	return ""
}
