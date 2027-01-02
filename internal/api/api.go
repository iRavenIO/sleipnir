// Package api has the routes of the service. It makes runs and shows them. It asks no model and runs no tool.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/queue"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/log/objstore"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
)

// Wake is the subject that tells the workers of a run that waits for one. Its message holds the id and nothing else.
const Wake = "odin.cmd.sleipnir.wake"

const (
	maxTask    = 256 << 10
	maxServers = 16
	// sweepEvery is how often what broke off is finished.
	sweepEvery = 10 * time.Minute
)

func init() {
	for _, c := range []struct {
		code    string
		status  int
		message string
	}{
		{"policy_unsupported", 400, "This version takes no policy. Every call of a tool is a question to the person."},
		{"run_active", 409, "The run is at work. Stop it first."},
		{"run_ended", 409, "The run has ended. A message opens it again."},
		{"policy_required", 409, "No setting holds a policy for the runs of clients."},
		{"origin_closed", 409, "No run can begin for this origin any more."},
		{"origin_too_old", 409, "This origin is older than eight days."},
		{"origin_too_early", 409, "The time in the id of this origin is ahead of the clock."},
		{"origin_not_allowed", 403, "No setting gives the client of this key a name for its origins."},
		{"ask_answered", 409, "This question has an answer already, or its time is over."},
		{"tools_unavailable", 502, "A server of tools that the run names does not answer, or its tools cannot be used."},
		{"not_ready", 503, "An administrator has to choose a model for the service first, whose window is large enough, and give the service its key."},
		{"credential_unavailable", 503, "The run could not get its credential. Try again later."},
	} {
		errs.Register(c.code, c.status, c.message)
	}
}

// Defaults are what the settings of the service say about a new run.
type Defaults struct {
	Model, Door string
	Window      int
	// Servers are the addresses of the MCP servers that a run may name.
	Servers map[string]string
	// Products are the short names of the programs that may name an origin, by the clients of their keys.
	Products map[string]string
	// Policy is the document that holds for every run of a client, as JSON.
	Policy string
	// Limits are the most that a run can have.
	Limits log.Limits
}

// Publisher sends a message. *queue.Conn is one.
type Publisher interface {
	Publish(ctx context.Context, subject string, by queue.Actor, data any) error
}

// Service is what the routes need.
type Service struct {
	Table *runs.Table
	Logs  *runs.Logs
	Keys  *once.Keeper
	Queue Publisher
	Live  Listener
	// Stopping is closed when the service is about to end, and with it each stream.
	Stopping <-chan struct{}
	Defaults func() Defaults
	// Tools asks MCP servers for their tools.
	Tools func(ctx context.Context, servers map[string]string) ([]tool.Tool, error)
	// Creds gives a run what it shows at the other products of Odin.
	Creds   Credentials
	Program string
}

// Credentials are those of the runs. *cred.Keeper is one.
type Credentials interface {
	Begin(ctx context.Context, run, token string) error
	// Ready gives cred.ErrNoKey while the service has no key at Heimdall.
	Ready(ctx context.Context) error
	Living(ctx context.Context, run string) (bool, error)
	End(ctx context.Context, run string) error
}

// Register adds the routes. A user holds every permission for the user's own runs. A key with the scope of a permission has to
// name the user. A key with ScopeClient makes, reads and stops the runs of its client, and reads no content.
func (s *Service) Register(rt *authz.Router) {
	may := func(what string) authz.Rule { return authz.Rule{Permission: "sleipnir.run." + what, AllowUser: true} }
	client := func(what string) authz.Rule {
		return authz.Rule{Permission: ScopeClient, AllowUser: true, UserScope: "sleipnir.run." + what}
	}
	rt.Handle("POST /sleipnir/v1/runs", s.create, client("create"), httpx.Idempotent())
	rt.Handle("GET /sleipnir/v1/runs", s.list, client("read"))
	rt.Handle("GET /sleipnir/v1/runs/{id}", s.get, client("read"))
	rt.Handle("GET /sleipnir/v1/runs/{id}/events", s.events, may("read"))
	rt.Handle("GET /sleipnir/v1/runs/{id}/events/follow", s.follow, may("read"))
	rt.Handle("GET /sleipnir/v1/runs/{id}/blobs/{sha256}", s.blob, may("read"))
	rt.Handle("POST /sleipnir/v1/runs/{id}/messages", s.message, may("control"), httpx.Idempotent())
	rt.Handle("POST /sleipnir/v1/runs/{id}/interrupt", s.signal(log.SignalInterrupt), may("control"))
	rt.Handle("POST /sleipnir/v1/runs/{id}/stop", s.signal(log.SignalStop), client("control"))
	rt.Handle("GET /sleipnir/v1/runs/{id}/asks", s.asks, may("answer"))
	rt.Handle("POST /sleipnir/v1/runs/{id}/asks/{ask}/answer", s.answer, may("answer"))
	rt.Handle("PUT /sleipnir/v1/origins/{id}/close", s.closeOrigin, authz.Rule{Permission: ScopeClient})
	rt.Handle("DELETE /sleipnir/v1/runs/{id}", s.remove, may("delete"))
}

// runID gives the id in the address. What is no id is no run.
func runID(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if log.CheckRunID(id) != nil {
		return "", errs.New("not_found")
	}
	return id, nil
}

// limits are those of a request: nil where it names none.
type limits struct {
	Turns      *int `json:"turns"`
	Minutes    *int `json:"minutes"`
	ModelCalls *int `json:"model_calls"`
}

// within gives the limits of a run, or the name of one that is above that of the service.
func (l limits) within(most log.Limits) (log.Limits, string) {
	out := most
	for _, one := range []struct {
		name string
		want *int
		to   *int
	}{{"limits.turns", l.Turns, &out.Turns}, {"limits.minutes", l.Minutes, &out.Minutes}, {"limits.model_calls", l.ModelCalls, &out.ModelCalls}} {
		if one.want == nil {
			continue
		}
		if *one.want < 1 || *one.want > *one.to {
			return out, one.name
		}
		*one.to = *one.want
	}
	return out, ""
}

func (s *Service) create(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	owner, err := ownerOf(r, "create")
	if err != nil {
		return err
	}
	var in struct {
		ofClient
		inForm
		Inputs       []loop.Input    `json:"inputs"`
		Task         string          `json:"task"`
		Instructions string          `json:"instructions"`
		Tools        []string        `json:"tools"`
		Limits       limits          `json:"limits"`
		Policy       json.RawMessage `json:"policy"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	// Never passed over: the caller would believe that it holds.
	if in.Policy != nil {
		return errs.New("policy_unsupported")
	}
	var from runs.Origin
	if in.Origin != nil && owner.client {
		if from, err = s.origin(owner, in.Origin.ID); err != nil {
			return err
		}
		if r.Header.Get("Idempotency-Key") != "" {
			return httpx.Invalid("Idempotency-Key")
		}
		// Whatever the rest of the body says: this origin has its run.
		if began, err := s.Table.Origin(ctx, from); err == nil && !began.Making {
			return s.began(w, r, began)
		} else if err != nil && !errs.Is(err, "not_found") {
			return err
		}
	}
	if strings.TrimSpace(in.Task) == "" || len(in.Task) > maxTask {
		return httpx.Invalid("task")
	}
	if len(in.Instructions) > maxTask {
		return httpx.Invalid("instructions")
	}
	def := s.Defaults()
	if def.Model == "" || def.Window != 0 && def.Window < loop.MinWindow {
		return errs.New("not_ready")
	}
	lower, wrong := in.Limits.within(def.Limits)
	if wrong != "" {
		return httpx.Invalid(wrong)
	}
	if wrong = in.ofClient.wrong(owner.client, in.Instructions, in.Limits); wrong != "" {
		return httpx.Invalid(wrong)
	}
	if loop.CheckInputs(in.Inputs) != nil {
		return httpx.Invalid("inputs")
	}
	if wrong = in.inForm.wrong(len(in.Tools)); wrong != "" {
		return httpx.Invalid(wrong)
	}
	servers := map[string]string{}
	for _, name := range in.Tools {
		address, known := def.Servers[name]
		if _, twice := servers[name]; !known || twice || len(in.Tools) > maxServers {
			return httpx.Invalid("tools")
		}
		servers[name] = address
	}
	c := loop.Create{Model: def.Model, Door: def.Door, Window: def.Window, Task: in.Task, Limits: lower, Person: !owner.client,
		Origin: in.Origin, Tags: in.Tags, Marked: in.Marked, Form: in.Form, Facts: in.Facts, OnlyForm: in.OnlyForm, Inputs: in.Inputs}
	// The window in the settings is that of their model.
	if owner.client && in.Model != def.Model {
		c.Model, c.Window = in.Model, 0
	}
	if in.Instructions != "" {
		c.System = []string{in.Instructions}
	}
	want := asked{Create: c, Servers: servers}
	if owner.client {
		if want.Policy, err = s.forClients(ctx, def); err != nil {
			return err
		}
	}
	if in.Origin != nil {
		return s.createFor(w, r, owner, from, in.Ceiling, want)
	}
	id, sealedKey, err := s.row(ctx, owner, in.Ceiling)
	if err != nil {
		return err
	}
	want.Create.Run = id
	if !owner.client {
		if err := s.credential(r, id); err != nil {
			return err
		}
	}
	if err := s.begin(ctx, want, sealedKey); err != nil {
		return err
	}
	if err := s.Table.Open(ctx, id); err != nil {
		return err
	}
	s.wake(ctx, id)
	run, err := s.Table.Get(ctx, id, owner.id)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusCreated, show(run))
}

// row gives the id of the run that this request makes, and its sealed data key. It is the run of an earlier try of the
// same request if that one broke off.
func (s *Service) row(ctx context.Context, owner owner, ceiling int64) (id, sealedKey string, err error) {
	if id, found := once.Found(ctx); found {
		sealedKey, err = s.Table.Key(ctx, id, owner.id)
		return id, sealedKey, err
	}
	id = log.NewRunID()
	if sealedKey, err = s.Logs.NewKey(ctx, id); err != nil {
		return "", "", err
	}
	if owner.client {
		err = s.Table.MakeForClient(ctx, id, owner.id, sealedKey, ceiling)
	} else {
		err = s.Table.Make(ctx, id, owner.id, sealedKey)
	}
	if once.TakenOver(err) {
		err = httpx.InProgress()
	}
	return id, sealedKey, err
}

// begin writes the beginning of the log, unless an earlier try has done so.
func (s *Service) begin(ctx context.Context, want asked, sealedKey string) error {
	c := want.Create
	store, err := s.Logs.Open(ctx, c.Run, sealedKey)
	if err != nil {
		return err
	}
	entries, err := store.Read(ctx, 1)
	if err != nil || len(entries) > 0 {
		return err
	}
	tools, err := s.Tools(ctx, want.Servers)
	if err != nil {
		// The error can hold text of the server.
		logx.Event(ctx, "run.tools_not_read", logx.ErrorKind("server"))
		return errs.New("tools_unavailable")
	}
	var rules policy.Policy
	if want.Policy != "" {
		if rules, err = policy.Read([]byte(want.Policy)); err != nil {
			return err
		}
		sum, err := store.PutBlob(ctx, []byte(want.Policy))
		if err != nil {
			return err
		}
		c.Policies = []string{sum}
	}
	_, err = loop.Start(ctx, loop.Config{Policy: rules, Store: store, Keeper: &log.MemoryKeeper{}, Door: noDoor{}, Tools: tools, MaxTokens: 1,
		Program: s.Program}, c)
	if errors.Is(err, log.ErrConflict) {
		return nil // another try of the same request was faster
	}
	return err
}

// noDoor is the door of a program that asks no model.
type noDoor struct{}

func (noDoor) Call(context.Context, *door.Request, door.Options, func(door.Event)) (*door.Answer, error) {
	return nil, errors.New("api: this service asks no model")
}

func show(r runs.Run) map[string]any {
	at := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.Format("2006-01-02T15:04:05.000Z")
	}
	var cause any
	if r.Cause != "" {
		cause = r.Cause
	}
	var ceiling any
	if r.OwnerKind == runs.OwnerClient {
		ceiling = r.Ceiling
	}
	var origin any
	if r.Origin != "" {
		origin = r.Origin
	}
	return map[string]any{"id": r.ID, "owner_kind": r.OwnerKind, "owner_id": r.Owner, "ceiling_credits": ceiling, "origin": origin, "state": r.State, "cause": cause,
		"counts":     map[string]int64{"turns": r.Turns, "model_calls": r.ModelCalls, "tool_calls": r.ToolUses},
		"created_at": at(r.CreatedAt), "updated_at": at(r.UpdatedAt), "ended_at": at(r.EndedAt), "result": nil, "sentence": nil, "read": nil}
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) error {
	owner, err := ownerOf(r, "read")
	if err != nil {
		return err
	}
	if r.URL.Query().Has("origin") {
		return s.listOrigin(w, r, owner)
	}
	kind := r.URL.Query().Get("owner_kind")
	switch {
	case kind != "" && kind != runs.OwnerUser && kind != runs.OwnerClient:
		return httpx.Invalid("owner_kind")
	case kind == runs.OwnerClient && !owner.client && !readsAll(r):
		return errs.New("forbidden")
	}
	page, err := httpx.ReadPage(r)
	if err != nil {
		return err
	}
	var before string
	if page.Cursor != "" {
		if err := httpx.DecodeCursor(page.Cursor, &before); err != nil || log.CheckRunID(before) != nil {
			return httpx.Invalid("cursor")
		}
	}
	var found []runs.Run
	switch {
	case kind == runs.OwnerClient && !owner.client:
		found, err = s.Table.ListOfClients(r.Context(), before, page.Limit+1)
	case kind != runs.OwnerUser || !owner.client: // a client has no runs of a user
		found, err = s.Table.List(r.Context(), owner.id, before, page.Limit+1)
	}
	if err != nil {
		return err
	}
	var next any
	if len(found) > page.Limit {
		found = found[:page.Limit]
		next = httpx.EncodeCursor(found[len(found)-1].ID)
	}
	items := []any{}
	for _, run := range found {
		items = append(items, show(run))
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"runs": items, "next_cursor": next})
}

func (s *Service) get(w http.ResponseWriter, r *http.Request) error {
	run, err := s.find(r, "read", true)
	if err != nil {
		return err
	}
	out := show(run)
	if run.State != runs.Ended {
		return httpx.JSON(w, http.StatusOK, out)
	}
	ctx := r.Context()
	key, err := s.Table.Key(ctx, run.ID, run.Owner)
	if err != nil {
		return err
	}
	store, err := s.Logs.Open(ctx, run.ID, key)
	if err != nil {
		return err
	}
	entries, err := store.Read(ctx, 1)
	if err != nil {
		return err
	}
	out["sentence"], out["read"] = atEnd(entries)
	if run.Outcome != "" {
		if out["result"], err = handed(ctx, store, run); err != nil {
			return err
		}
	}
	return httpx.JSON(w, http.StatusOK, out)
}

// atEnd gives the sentence of the end, and how far the authors of what the run has read are trusted. It gives no text of
// the run, because a key may read none.
func atEnd(entries []log.Entry) (sentence any, read map[string]any) {
	read = map[string]any{"level": nil}
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.Mark:
			read["level"] = "stranger"
		case *log.End:
			sentence = body.Sentence
		}
	}
	return sentence, read
}

// handed reads what a run with a form has handed in.
func handed(ctx context.Context, store *objstore.Store, run runs.Run) (map[string]any, error) {
	value, err := store.GetBlob(ctx, run.Value, 0, -1)
	if err != nil {
		return nil, err
	}
	return map[string]any{"outcome": run.Outcome, run.Outcome: json.RawMessage(value), "tries": run.Tries}, nil
}

func (s *Service) remove(w http.ResponseWriter, r *http.Request) error {
	owner, err := ownerOf(r, "delete")
	if err != nil {
		return err
	}
	id, err := runID(r)
	if err != nil {
		return err
	}
	of := owner.id
	if readsAll(r) {
		if run, err := s.Table.GetOfClient(r.Context(), id); err == nil {
			of = run.Owner
		} else if !errs.Is(err, "not_found") {
			return err
		}
	}
	if err := s.Table.BeginRemoval(r.Context(), id, of); errors.Is(err, runs.ErrActive) {
		return errs.New("run_active")
	} else if err != nil {
		return err
	}
	if err := s.finishRemoval(r.Context(), id); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// finishRemoval deletes the log and then the row, so that a row is left as long as anything else is.
func (s *Service) finishRemoval(ctx context.Context, id string) error {
	if living, err := s.Creds.Living(ctx, id); err == nil && living && s.Creds.End(ctx, id) != nil {
		logx.Event(ctx, "run.credential_not_ended", logx.ErrorKind("heimdall")) // it ends by itself within the hour
	}
	if err := s.Logs.Remove(ctx, id); err != nil {
		return err
	}
	if err := s.Keys.ForgetMade(ctx, id); err != nil {
		return err
	}
	return s.Table.Removed(ctx, id)
}

// Sweep finishes the removals that broke off, and removes the runs whose create broke off an hour ago.
func (s *Service) Sweep(ctx context.Context) error {
	left, err := s.Table.Leftover(ctx)
	for _, id := range left {
		err = errors.Join(err, s.finishRemoval(ctx, id))
	}
	return err
}

// Keep sweeps until ctx ends.
func (s *Service) Keep(ctx context.Context) {
	tick := time.NewTicker(sweepEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
				logx.Event(ctx, "run.sweep_failed", logx.ErrorKind("store"))
			}
		}
	}
}
