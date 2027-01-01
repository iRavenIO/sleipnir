package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/queue"

	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/policy"
)

// put puts an item into the inbox of a run and tells whoever holds the run, or whoever takes it next.
func (s *Service) put(ctx context.Context, run runs.Run, store log.Store, item string, body log.Body) error {
	data, err := log.MarshalItem(body)
	if err != nil {
		return err
	}
	if err := store.PutItem(ctx, item, data); err != nil {
		return err
	}
	_, message := body.(*log.User)
	// A message is not taken before the question that the run waits for has its answer.
	if err := s.Table.Tell(ctx, run.ID, !message); errs.Is(err, "not_found") {
		// Somebody has removed the run meanwhile, and the item came after everything else was deleted.
		return errors.Join(err, s.Logs.Remove(ctx, run.ID))
	} else if err != nil {
		return err
	}
	s.wake(ctx, run.ID)
	return nil
}

// wake says that there is something to do for a run. Without the message a worker finds it by itself, only later.
func (s *Service) wake(ctx context.Context, id string) {
	if err := s.Queue.Publish(ctx, Wake, queue.Actor{}, map[string]string{"run": id}); err != nil {
		logx.Event(ctx, "run.wake_not_sent", logx.ErrorKind("queue"))
	}
}

// message steers a run that is at work, and opens one that has ended.
func (s *Service) message(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Text string `json:"text"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if strings.TrimSpace(in.Text) == "" || len(in.Text) > maxTask {
		return httpx.Invalid("text")
	}
	run, store, err := s.open(r, "control", false)
	if err != nil {
		return err
	}
	ctx := r.Context()
	// An earlier try of the same request may have put the item there. The log knows one that comes twice.
	item, found := once.Found(ctx)
	if !found {
		item = log.NewItemID()
		if made := once.Made(ctx, item); len(made) > 0 {
			if _, err := s.Table.DB.Exec(ctx, made...); once.TakenOver(err) {
				return httpx.InProgress()
			} else if err != nil {
				return err
			}
		}
	}
	if err := s.credential(r, run.ID); err != nil {
		return err
	}
	if err := s.put(ctx, run, store, item, &log.User{Text: in.Text}); err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusAccepted, map[string]string{"id": item})
}

// signal interrupts or stops a run.
func (s *Service) signal(what log.SignalType) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		run, store, err := s.open(r, "control", what == log.SignalStop)
		if err != nil {
			return err
		}
		if run.State == runs.Ended {
			return errs.New("run_ended")
		}
		if err := s.put(r.Context(), run, store, log.NewItemID(), &log.Signal{Signal: what, Who: credential.From(r.Context()).User}); err != nil {
			return err
		}
		return httpx.NoContent(w)
	}
}

// question is an open question as a client sees it.
type question struct {
	Ask     string `json:"ask"`
	Tool    string `json:"tool"`
	Touches string `json:"touches"`
	Args    string `json:"args"`
	Until   string `json:"until"`
}

// questions gives the questions of a run that nobody has answered.
func questions(entries []log.Entry) []question {
	out := []question{}
	for _, e := range loop.OpenAsks(entries) {
		ask := e.Body.(*log.Ask)
		until := e.At.Add((policy.Questions{}).Timeout()) // as the worker has it
		out = append(out, question{ask.Ask, ask.Tool, ask.Touches, ask.Args, until.UTC().Format(time.RFC3339)})
	}
	return out
}

func (s *Service) asks(w http.ResponseWriter, r *http.Request) error {
	_, store, err := s.open(r, "answer", false)
	if err != nil {
		return err
	}
	entries, err := store.Read(r.Context(), 1)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"asks": questions(entries)})
}

// answer answers a question. The first answer counts.
func (s *Service) answer(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Verdict log.Verdict `json:"verdict"`
		Words   string      `json:"words"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	switch in.Verdict {
	case log.VerdictYes, log.VerdictYesForRun, log.VerdictNo:
	default:
		return httpx.Invalid("verdict")
	}
	if len(in.Words) > maxTask {
		return httpx.Invalid("words")
	}
	run, store, err := s.open(r, "answer", false)
	if err != nil {
		return err
	}
	ctx, ask := r.Context(), r.PathValue("ask")
	entries, err := store.Read(ctx, 1)
	if err != nil {
		return err
	}
	isOpen, asked := false, false
	for _, e := range entries {
		if body, ok := e.Body.(*log.Ask); ok && body.Ask == ask {
			asked = true
		}
	}
	for _, q := range questions(entries) {
		isOpen = isOpen || q.Ask == ask
	}
	switch {
	case !asked:
		return errs.New("not_found")
	case !isOpen:
		return errs.New("ask_answered")
	}
	if err := s.credential(r, run.ID); err != nil {
		return err
	}
	// A question has one place for its answer, so the second of two that come at once finds it taken.
	item := log.ItemPrefix + strings.TrimPrefix(ask, log.AskPrefix)
	err = s.put(ctx, run, store, item, &log.Answer{Ask: ask, Verdict: in.Verdict, By: log.ByPerson, Who: credential.From(r.Context()).User, Words: in.Words})
	if errors.Is(err, log.ErrConflict) {
		return errs.New("ask_answered")
	}
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}
