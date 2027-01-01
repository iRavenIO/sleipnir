package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"

	"github.com/iRavenIO/sleipnir/internal/cred"
)

// credential gives a run a new credential from the token of this request. So a run can work for a while after its user has
// sent something, however long it waited before. A request that brings no token, or one that may not ask a model, changes
// nothing for a run whose credential is good.
func (s *Service) credential(r *http.Request, run string) error {
	ctx, caller := r.Context(), credential.From(r.Context())
	err := errs.New("forbidden", map[string]any{"reason": "no_token_of_the_user"})
	if scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " "); caller.Kind == credential.User && strings.EqualFold(scheme, "bearer") {
		began := s.Creds.Begin(ctx, run, strings.TrimSpace(token))
		if began == nil {
			return nil
		}
		err = refusal(began, caller)
	}
	if living, lookErr := s.Creds.Living(ctx, run); lookErr == nil && living {
		logx.Event(ctx, "run.credential_not_renewed", logx.ID(run))
		return nil
	}
	return err
}

// refusal says to the caller why there is no credential.
func refusal(err error, caller credential.Caller) *errs.Error {
	var refused *cred.Refused
	switch {
	case errors.Is(err, cred.ErrNoKey):
		return errs.New("not_ready")
	case !errors.As(err, &refused):
		return errs.New("credential_unavailable")
	case refused.Code == "invalid_grant":
		return errs.New("invalid_token") // it ended a moment ago
	case refused.Code == "forbidden" && caller.App:
		return errs.New("forbidden", map[string]any{"scope": "huginn.call"}) // the user has not allowed it to the application
	}
	return errs.New("not_ready") // the key of the service is wrong, or may do too little
}
