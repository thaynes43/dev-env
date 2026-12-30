package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/keeper"
)

var phoneNoticeTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|\+00:00)$`)

func (s *Server) portalPhoneAdded(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if c.kind != kindPortalApprovals {
		return 0, nil, forbidden("only the approval app may report a new phone")
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		return 0, nil, badRequest("this route takes no query")
	}
	var raw json.RawMessage
	if err := decodeJSON(w, r, 512, &raw, true); err != nil {
		return 0, nil, err
	}
	var body apiv1.PhoneAddedRequest
	if strict, err := kjson.UnmarshalStrict(raw, &body); err != nil || len(strict) != 0 {
		return 0, nil, badRequest("the body must contain only id and addedAt, once each")
	}
	if !apiv1.ValidPhoneNoticeID(body.ID) {
		return 0, nil, badRequest("id must be 64 lowercase hex characters")
	}
	if !phoneNoticeTimestamp.MatchString(body.AddedAt) {
		return 0, nil, badRequest("addedAt must be an RFC 3339 timestamp in UTC")
	}
	addedAt, err := time.Parse(time.RFC3339, body.AddedAt)
	if err != nil {
		return 0, nil, badRequest("addedAt must be an RFC 3339 timestamp in UTC")
	}
	now := s.now()
	if addedAt.Before(now.Add(-apiv1.PhoneNoticeMaxAge)) || addedAt.After(now.Add(apiv1.PhoneNoticeClockSkew)) {
		return 0, nil, badRequest("addedAt is outside the phone notice time window")
	}
	store := keeper.PhoneNoticeStore{Namespace: s.PhoneNoticeNamespace, Reader: s.Live, Writer: s.Client}
	err = store.Enqueue(ctx, body.ID, addedAt, now)
	if errors.Is(err, keeper.ErrPhoneNoticeRate) {
		return 0, nil, tooManyRequests("at most five new phone notices in 24 hours")
	}
	if err != nil {
		return 0, nil, unavailable("phone notice store unavailable")
	}
	return http.StatusOK, nil, nil
}
