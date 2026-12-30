package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	phoneOperatorTimeout = 2 * time.Second
	phoneNoticeTimeout   = time.Second
)

type phoneAsks struct {
	mount  phoneConfigMount
	source AsksSource
}

func (s phoneAsks) withTokenPath() (AsksSource, error) {
	path, err := s.mount.operatorTokenPath()
	source := s.source
	source.path = path
	return source, err
}

func (s phoneAsks) open(ctx context.Context, cursor string) (apiv1.AskList, error) {
	source, err := s.withTokenPath()
	if err != nil {
		return apiv1.AskList{}, err
	}
	token, err := source.credential()
	if err != nil {
		return apiv1.AskList{}, err
	}
	return source.readPage(ctx, apiv1.AskStateFilterOpen, cursor, token)
}

func (s phoneAsks) readAsk(ctx context.Context, id string) (apiv1.Ask, error) {
	source, err := s.withTokenPath()
	if err != nil {
		return apiv1.Ask{}, err
	}
	return source.readAsk(ctx, id)
}

func (s phoneAsks) answer(ctx context.Context, id string, input apiv1.AskAnswerRequest) (*apiv1.Ask, error) {
	source, err := s.withTokenPath()
	if err != nil {
		return nil, err
	}
	return source.answer(ctx, id, input)
}

func (s phoneAsks) phoneAdded(ctx context.Context, now time.Time) int {
	ctx, cancel := context.WithTimeout(ctx, phoneNoticeTimeout)
	defer cancel()
	source, err := s.withTokenPath()
	if err != nil {
		return http.StatusServiceUnavailable
	}
	token, err := source.credential()
	if err != nil {
		return http.StatusServiceUnavailable
	}
	var random [32]byte
	rand.Read(random[:])
	body, err := json.Marshal(apiv1.PhoneAddedRequest{
		ID: hex.EncodeToString(random[:]), AddedAt: now.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return http.StatusServiceUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, source.apiOrigin()+apiv1.PortalPhoneAddedPath, bytes.NewReader(body))
	if err != nil {
		return http.StatusServiceUnavailable
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", mediaJSON)
	resp, err := source.client.Do(req)
	if err != nil {
		return http.StatusServiceUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}
