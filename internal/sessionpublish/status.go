package sessionpublish

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	publishStatusTTL     = time.Minute
	publishStatusSlots   = 128
	maxPublishedChecks   = 100
	maxPublishedComments = 24
)

var ErrPullNotFound = errors.New("this session has no published pull request")

type publishStatusCache struct {
	mu      sync.Mutex
	fetch   singleflight.Group
	entries map[string]cachedPublishStatus
}

type cachedPublishStatus struct {
	value apiv1.PublishedPull
	err   error
	until time.Time
}

func (p *Publisher) Status(ctx context.Context, repo, session, uid string) (apiv1.PublishedPull, error) {
	repo = strings.ToLower(repo)
	if !p.Allows(repo) || !sessionName.MatchString(session) || uid == "" {
		return apiv1.PublishedPull{}, ErrRepo
	}
	key := repo + "/" + session + "/" + uid
	res := p.status.fetch.DoChan(key, func() (any, error) {
		return p.cachedStatus(ctx, key, repo, "duet/"+session, digest([]byte(uid)))
	})
	select {
	case <-ctx.Done():
		return apiv1.PublishedPull{}, ctx.Err()
	case result := <-res:
		if result.Err != nil {
			return apiv1.PublishedPull{}, result.Err
		}
		return result.Val.(apiv1.PublishedPull), nil
	}
}

func (p *Publisher) cachedStatus(ctx context.Context, key, repo, branch, owner string) (apiv1.PublishedPull, error) {
	cache := &p.status
	now := time.Now()
	cache.mu.Lock()
	for k, entry := range cache.entries {
		if !now.Before(entry.until) {
			delete(cache.entries, k)
		}
	}
	if entry, found := cache.entries[key]; found {
		cache.mu.Unlock()
		return entry.value, entry.err
	}
	// Reserve a cache slot before external reads. Active readers always
	// retain their result for the full TTL, even after a failed lookup.
	if len(cache.entries) >= publishStatusSlots {
		cache.mu.Unlock()
		return apiv1.PublishedPull{}, errors.New("the publish status cache is full; try again in a minute")
	}
	if cache.entries == nil {
		cache.entries = make(map[string]cachedPublishStatus)
	}
	cache.entries[key] = cachedPublishStatus{until: now.Add(2 * publishStatusTTL)}
	cache.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	token, err := readToken(p.tokenFile)
	var result apiv1.PublishedPull
	if err == nil {
		g := github{client: p.client, root: p.root, repo: repo, token: token}
		result, err = g.pullStatus(ctx, branch, owner)
	}

	cache.mu.Lock()
	cache.entries[key] = cachedPublishStatus{value: result, err: err, until: time.Now().Add(publishStatusTTL)}
	cache.mu.Unlock()
	return result, err
}

func (g github) pullStatus(ctx context.Context, branch, owner string) (apiv1.PublishedPull, error) {
	var result apiv1.PublishedPull
	pulls, err := g.pulls(ctx, branch)
	if err != nil {
		return result, err
	}
	if len(pulls) == 0 {
		return result, ErrPullNotFound
	}
	pr := pulls[0]
	if len(pulls) != 1 || pr.Number <= 0 || pr.Head.Ref != branch || !ValidHead(pr.Head.SHA) ||
		!strings.EqualFold(pr.Head.Repo.FullName, g.repo) || !strings.EqualFold(pr.Base.Repo.FullName, g.repo) ||
		(pr.State != "open" && pr.State != "closed") {
		return result, ErrConflict
	}
	commit, err := g.commit(ctx, pr.Head.SHA)
	if err != nil {
		return result, err
	}
	if keys, _ := publishedIntents(commit.Message, owner); len(keys) == 0 {
		return result, ErrPullNotFound
	}
	result.PublishResult = g.receipt(pr, pr.Head.SHA)
	result.State = pr.State
	if pr.State == "closed" {
		if pr.MergedAt != nil {
			result.State = "merged"
		}
	}

	var checks struct {
		Count int                    `json:"total_count"`
		Runs  []apiv1.PublishedCheck `json:"check_runs"`
	}
	if err := g.request(ctx, http.MethodGet, "/commits/"+pr.Head.SHA+"/check-runs",
		url.Values{"per_page": {strconv.Itoa(maxPublishedChecks)}}, nil, &checks, false); err != nil {
		return apiv1.PublishedPull{}, err
	}
	if checks.Runs == nil || len(checks.Runs) > maxPublishedChecks || checks.Count < len(checks.Runs) {
		return apiv1.PublishedPull{}, errors.New("GitHub did not confirm a bounded check list")
	}
	result.Checks = checks.Runs
	result.Truncated = checks.Count > len(checks.Runs)
	for i := range result.Checks {
		check := &result.Checks[i]
		check.Name = publishStatusText(check.Name, 160)
		check.Status = publishStatusText(check.Status, 32)
		check.Conclusion = publishStatusText(check.Conclusion, 32)
	}

	var comments []struct {
		apiv1.PublishedReviewComment
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := g.request(ctx, http.MethodGet, "/pulls/"+strconv.Itoa(pr.Number)+"/comments",
		url.Values{"per_page": {strconv.Itoa(maxPublishedComments + 1)}, "sort": {"updated"}, "direction": {"desc"}},
		nil, &comments, false); err != nil {
		return apiv1.PublishedPull{}, err
	}
	if comments == nil || len(comments) > maxPublishedComments+1 {
		return apiv1.PublishedPull{}, errors.New("GitHub did not confirm a bounded review comment list")
	}
	result.Truncated = result.Truncated || len(comments) > maxPublishedComments
	result.ReviewComments = make([]apiv1.PublishedReviewComment, 0, min(len(comments), maxPublishedComments))
	for _, c := range comments[:min(len(comments), maxPublishedComments)] {
		comment := c.PublishedReviewComment
		comment.Author = publishStatusText(c.User.Login, 128)
		comment.Path = publishStatusText(comment.Path, apiv1.MaxPublishPath)
		comment.Body = publishStatusText(comment.Body, 2048)
		result.ReviewComments = append(result.ReviewComments, comment)
	}
	return result, nil
}

func publishStatusText(s string, maxBytes int) string {
	for _, shape := range tokenShapes {
		s = shape.pattern.ReplaceAllString(s, "[redacted]")
	}
	s = strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) <= maxBytes {
		return s
	}
	for !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes] + "…"
}
