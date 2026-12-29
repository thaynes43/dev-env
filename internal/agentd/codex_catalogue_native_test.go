//go:build linux

package agentd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

func TestPinnedCodexCatalogueRefreshDoesNotRotateProjectedAuth(t *testing.T) {
	binary := pinnedCodexBinary(t)
	home := t.TempDir()
	s := Settings{
		Home:            home,
		CodexHome:       filepath.Join(home, ".codex"),
		StateDir:        filepath.Join(home, ".agentd"),
		CodexAccessFile: filepath.Join(home, "synthetic-projection.json"),
	}
	now := time.Now()
	projectedAt := now.Add(-10 * time.Minute)
	// The projection was valid outside the five-minute window when installed.
	// At native launch the access token is still valid but due for refresh.
	access := syntheticAgentCodexAccessWithExpiry(t, projectedAt, now.Add(2*time.Minute), 1)
	projected, err := codexauth.Encode(access, projectedAt)
	if err != nil {
		t.Fatal("encode synthetic keeper projection", err)
	}
	writeHostFixture(t, s.CodexAccessFile, string(projected))
	if err := SyncCodexAccess(s, projectedAt); err != nil {
		t.Fatal("install synthetic access-only projection", err)
	}
	authPath := filepath.Join(s.CodexHome, "auth.json")
	before, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}

	var validRefresh, catalogueFetched atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case !r.URL.IsAbs() && r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			var grant struct {
				ClientID     string  `json:"client_id"`
				GrantType    string  `json:"grant_type"`
				Reason       string  `json:"refresh_reason"`
				RefreshToken *string `json:"refresh_token"`
			}
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			if err != nil || codexauth.DecodeStrict(body, &grant) != nil ||
				grant.ClientID != "app_EMoamEEZ73f0CkXaXp7hrann" || grant.GrantType != "refresh_token" ||
				grant.Reason != "proactive_expiry" || grant.RefreshToken == nil || *grant.RefreshToken != "" {
				t.Error("near-expiry refresh did not carry the expected empty grant")
			} else {
				validRefresh.Store(true)
			}
			if r.URL.RawQuery != "" || len(r.Header.Values("Authorization")) != 0 ||
				len(r.Header.Values("Cookie")) != 0 || len(r.Header.Values("ChatGPT-Account-Id")) != 0 {
				t.Error("refresh carried unexpected query parameters or auth headers")
			}
			for _, values := range r.Header {
				for _, value := range values {
					if strings.Contains(value, access.AccessToken) || strings.Contains(value, access.AccountID) {
						t.Error("refresh carried projected credentials in a header")
					}
				}
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
		case !r.URL.IsAbs() && r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			catalogueFetched.Store(true)
			if !validRefresh.Load() || r.Header.Get("Authorization") != "Bearer "+access.AccessToken {
				t.Error("catalogue fetch did not use the original access token after proactive refresh")
			}
			_, _ = io.WriteString(w, `{"models":[]}`)
		default:
			// The fixture also rejects proxy traffic, without forwarding it.
			t.Error("native catalogue attempted an unexpected endpoint")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer backend.Close()
	config := fmt.Sprintf(`cli_auth_credentials_store = "file"
chatgpt_base_url = %q
openai_base_url = %q
[analytics]
enabled = false
`, backend.URL+"/backend-api/", backend.URL+"/v1")
	writeHostFixture(t, filepath.Join(s.CodexHome, "config.toml"), config)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	version, err := pinnedCodexCommand(ctx, binary, home, "--version").Output()
	if err != nil || strings.TrimSpace(string(version)) != "codex-cli "+managedCodexVersion {
		t.Fatal("incorrect pinned binary")
	}
	// This native entry point resolves catalogue auth without starting a turn.
	cmd := pinnedCodexCommand(ctx, binary, home, "debug", "models")
	cmd.Env = append(cmd.Env, "CODEX_REFRESH_TOKEN_URL_OVERRIDE="+backend.URL+"/oauth/token",
		"HTTP_PROXY="+backend.URL, "HTTPS_PROXY="+backend.URL, "ALL_PROXY="+backend.URL,
		"NO_PROXY=127.0.0.1")
	if err := cmd.Run(); err != nil {
		t.Fatal("native catalogue command failed", err)
	}
	if !validRefresh.Load() || !catalogueFetched.Load() {
		t.Fatal("native catalogue did not exercise both loopback endpoints")
	}
	after, err := os.ReadFile(authPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("native catalogue rewrote the projected auth.json")
	}
}
