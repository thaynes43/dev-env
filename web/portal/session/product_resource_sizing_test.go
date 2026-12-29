package session

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

func TestSelectedSessionResourceSizing(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	token := filepath.Join(t.TempDir(), "operator")
	if err := os.WriteFile(token, []byte(fixtureOperatorToken(apiv1.TokenAudience, now.Add(time.Hour))), 0o600); err != nil {
		t.Fatal(err)
	}
	const uid = "fixture-uid"
	for _, scenario := range []string{"new", "old", "malformed"} {
		t.Run(scenario, func(t *testing.T) {
			var queries []string
			cert, ca := mintNamed(t, operatorPortalHost)
			srv := serveTLS(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				resize := q.Get(apiv1.SessionResizeQuery)
				queries = append(queries, resize)
				w.Header().Set("Content-Type", "application/json")
				if resize != "" && q.Get(apiv1.PortalResourceSessionQuery) != uid {
					t.Error("wrong resource session requested")
				}
				if resize == "v1" && scenario == "old" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":"bad_request","message":"the portal reader does not accept \"resize\""}}`))
					return
				}
				type row struct {
					apiv1.PortalSessionSummary
					Sizing json.RawMessage `json:"resourceSizing,omitempty"`
				}
				rows := []row{
					{PortalSessionSummary: apiv1.PortalSessionSummary{Name: "selected", UID: uid, Repo: "dev-env", Phase: "Running", ObservedAt: now, Freshness: "observed"}},
					{PortalSessionSummary: apiv1.PortalSessionSummary{Name: "other", UID: "other-uid", Repo: "dev-env", Phase: "Running", ObservedAt: now, Freshness: "observed"}},
				}
				switch scenario {
				case "new":
					rows[0].Sizing = json.RawMessage(`{"requested":{"preset":"M","memoryLimit":"8Gi"},"configured":{"compute":{"memoryLimit":"24Gi"},"tmpLimit":"16Gi","differences":["memory limit"]},"actual":{"compute":{"memoryLimit":"12Gi"},"memory":{"workingSetBytes":7516192768,"limitBytes":8589934592,"nearLimit":true},"home":{"inodes":{"total":100,"available":1,"pressure":"critical"}}}}`)
				case "malformed":
					rows[0].Sizing = json.RawMessage(`{"actual":{"memory":false}}`)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"sessions": rows, "limit": 50, "complete": true, "freshness": "observed", "observedAt": now})
			}))
			source, err := newSessionSource(token, ca, func() time.Time { return now }, routeDial(map[string]string{operatorPortalHost: srv}))
			if err != nil {
				t.Fatal(err)
			}
			page, err := source.Read(t.Context(), portal.ProductFilter{Session: uid})
			if err != nil || !page.Connected || !page.Complete {
				t.Fatalf("resource view broke the page: %+v %v", page, err)
			}
			_, listed := countListed(page)
			if _, ok := sectionByTitle(listed["other"], "Resources"); ok {
				t.Fatal("unselected row shows resource sizing")
			}
			if _, ok := sectionByTitle(listed["selected"], "Resources"); !ok {
				t.Fatal("selected row has no resource panel")
			}
			render, err := portal.RenderProduct(page)
			if err != nil {
				t.Fatal(err)
			}
			wants := []string{"Resource sizing", "Unknown"}
			wantQueries := "v1"
			if scenario == "old" {
				wantQueries = "v1,"
			}
			if scenario == "new" {
				wants = []string{"requested 8Gi, configured 24Gi, actual 12Gi, cgroup 8Gi", "Differs from request", "7.0 GiB of 8.0 GiB (87%) (near limit)", "1 of 100 (1%) (critical)", "shares node disk"}
			}
			if strings.Join(queries, ",") != wantQueries {
				t.Fatalf("sizing requests: %+v", queries)
			}
			for _, want := range wants {
				if !strings.Contains(string(render), want) {
					t.Errorf("selected session page missing %q", want)
				}
			}
		})
	}
}
