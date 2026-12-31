package session

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/approvalpush"
	"github.com/thaynes43/dev-env/web/portal"
)

const (
	OpenRequestsPath   = AsksPath + "/open"
	approvalPushAction = AsksPath + "/notifications"
)

type ApprovalAppConfig struct {
	VAPIDPublicKey string
	Owner          approvalpush.Principal
}

func (app *ApprovalAppConfig) canSubscribe(p portal.Principal) bool {
	return app != nil && app.VAPIDPublicKey != "" && app.Owner.Is(p.Issuer, p.Subject)
}

func optionalApprovalApp(root string, asks *AsksSource) (*ApprovalAppConfig, error) {
	const rel = "config/approval-app.json"
	present, err := mountedPresent(filepath.Join(root, rel))
	if err != nil || !present {
		return nil, err
	}
	raw, err := readMountedBytes(root, rel, apiv1.ApprovalPushBodyLimit)
	if err != nil || !protocol.StrictPortalJSON(raw) {
		return nil, errProductionConfig
	}
	obj, err := jsonObject(raw)
	if err != nil || !exactKeys(obj, []string{"enabled"}, "vapidPublicKey", "issuer", "subjectSha256") {
		return nil, errProductionConfig
	}
	on, ok := jsonBool(obj["enabled"])
	if !ok {
		return nil, errProductionConfig
	}
	if !on {
		if len(obj) != 1 {
			return nil, errProductionConfig
		}
		return nil, nil
	}
	if len(obj) == 1 {
		return &ApprovalAppConfig{}, nil
	}
	key, keyOK := jsonString(obj["vapidPublicKey"])
	issuer, issuerOK := jsonString(obj["issuer"])
	digest, digestOK := jsonString(obj["subjectSha256"])
	owner := approvalpush.Principal{Issuer: issuer, SubjectSHA256: digest}
	_, validKey := apiv1.PushPublicKey(key)
	if asks == nil || !keyOK || !issuerOK || !digestOK || !validKey || !owner.Valid() {
		return nil, errProductionConfig
	}
	return &ApprovalAppConfig{VAPIDPublicKey: key, Owner: owner}, nil
}

func serveOpenRequests(w http.ResponseWriter, r *http.Request, c AssemblyConfig, key Handle, record Record) {
	page := portal.OpenRequestsPage{Href: OpenRequestsPath, BoardHref: AsksPath}
	status := http.StatusOK
	token, err := c.Asks.credential()
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), sessionReadTimeout)
		defer cancel()
		var complete bool
		page.Asks, complete, err = c.Asks.readOpen(ctx, token)
		if err == nil && !complete {
			page.Notice = "The list is incomplete. More requests may need you."
		}
	}
	if err != nil {
		page.Notice = "Open requests could not be read."
		status = http.StatusServiceUnavailable
	}
	if _, _, err := freshAskAuthorization(c, r, key, record); err != nil {
		authFailure(w, err)
		return
	}
	if c.ApprovalApp.VAPIDPublicKey == "" {
		// Before push is set up, an installer needs the owner's digest.
		slog.Default().Info("portal_approval_app_opened", "subject_sha256", approvalpush.SubjectSHA256(record.Principal.Subject))
	}
	page.Now = c.Now()
	if c.ApprovalApp.canSubscribe(record.Principal) {
		page.ApprovalPushKey = c.ApprovalApp.VAPIDPublicKey
		page.ApprovalPushAction = approvalPushAction
		page.CSRF = record.CSRF
	}
	body, policy, err := portal.RenderOpenRequests(page, maximumResponse*7/8)
	if err != nil {
		authFailure(w, portal.ErrUnavailable)
		return
	}
	w.Header().Set("Content-Security-Policy", policy)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func serveApprovalAsset(w http.ResponseWriter, r *http.Request, body []byte, media string) {
	authHeaders(w)
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
		r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		authFailure(w, portal.ErrDenied)
		return
	}
	w.Header().Set("Content-Type", media)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

func serveApprovalPush(w http.ResponseWriter, r *http.Request, c AssemblyConfig) {
	authHeaders(w)
	if r.Method != http.MethodPost || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		!validAskFormOrigin(r, c.Session) {
		authFailure(w, portal.ErrDenied)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 19*time.Second)
	defer cancel()
	r, key, record, _, err := authorizedAskAction(c, r.WithContext(ctx))
	if err != nil {
		authFailure(w, err)
		return
	}
	if !c.ApprovalApp.canSubscribe(record.Principal) {
		authFailure(w, portal.ErrDenied)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, apiv1.ApprovalPushBodyLimit)
	if r.ParseForm() != nil || !validApprovalPushForm(r, record) {
		authFailure(w, portal.ErrDenied)
		return
	}
	input := apiv1.ApprovalPushRequest{
		PhoneID: r.PostForm.Get("phoneId"),
		Issuer:  record.Principal.Issuer, Subject: record.Principal.Subject,
	}
	if len(r.PostForm) == 5 {
		input.Subscription = &apiv1.ApprovalPushSubscription{
			Endpoint: r.PostForm.Get("endpoint"), P256DH: r.PostForm.Get("p256dh"), Auth: r.PostForm.Get("auth"),
		}
	}
	if !input.Valid() {
		authFailure(w, portal.ErrDenied)
		return
	}
	r, _, err = freshAskAuthorization(c, r, key, record)
	if err != nil {
		authFailure(w, err)
		return
	}
	status := c.Asks.setApprovalPush(r.Context(), input)
	if status == http.StatusNoContent || status == http.StatusConflict || status == http.StatusGone {
		w.WriteHeader(status)
		return
	}
	if status == http.StatusForbidden || status == http.StatusUnauthorized {
		authFailure(w, portal.ErrDenied)
		return
	}
	authFailure(w, portal.ErrUnavailable)
}

func validApprovalPushForm(r *http.Request, record Record) bool {
	if len(r.PostForm) != 2 && len(r.PostForm) != 5 {
		return false
	}
	if len(r.PostForm["csrf"]) != 1 || len(r.PostForm["phoneId"]) != 1 ||
		!validAskCSRF(record, r.PostForm.Get("csrf")) {
		return false
	}
	if len(r.PostForm) == 5 {
		return len(r.PostForm["endpoint"]) == 1 && len(r.PostForm["p256dh"]) == 1 && len(r.PostForm["auth"]) == 1
	}
	return true
}

func (s *AsksSource) setApprovalPush(ctx context.Context, r apiv1.ApprovalPushRequest) int {
	if s == nil || s.client == nil {
		return 0
	}
	token, err := s.credential()
	if err != nil {
		return 0
	}
	body, err := json.Marshal(r)
	if err != nil {
		return 0
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiOrigin()+apiv1.PortalApprovalPushPath, bytes.NewReader(body))
	if err != nil {
		return 0
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", mediaJSON)
	resp, err := s.client.Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}
