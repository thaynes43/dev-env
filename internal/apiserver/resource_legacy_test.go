package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// The full request and response lines were captured from 65e280bb.
func TestLegacyResourceWire(t *testing.T) {
	verifyLegacyResourceWire(t, "legacy-resource-wire.jsonl", false)
}

// The promoted rows were captured from main 2d334fd0 with DESIGN-074 records.
func TestLegacyPromotedResourceWire(t *testing.T) {
	verifyLegacyResourceWire(t, "legacy-promoted-resource-wire.jsonl", true)
}

func verifyLegacyResourceWire(t *testing.T, fixture string, promoted bool) {
	t.Helper()
	var matrix bytes.Buffer
	out := json.NewEncoder(&matrix)
	for _, size := range []string{"S", "M", "L"} {
		if promoted && size == "L" {
			continue
		}
		for _, launch := range []struct{ agent, mode, model string }{
			{"claude", "task", "claude-opus-5-5"},
			{"claude", "local", "claude-opus-5-5"},
			{"claude", "remote", "claude-opus-5-5"},
			{"codex", "remote", "gpt-6-astra"},
		} {
			req := apiv1.CreateSessionRequest{Repo: "dev-env", Size: size, Agent: launch.agent, Mode: launch.mode, Model: launch.model}
			if req.Mode == "task" {
				req.Prompt = "Check the fixture."
			}
			s := &v1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: "fixture", Namespace: "default", UID: "fixture-uid"},
				Spec: v1alpha1.AgentSessionSpec{
					Repo: req.Repo, Size: v1alpha1.SizeClass(size), Agent: v1alpha1.AgentKind(req.Agent),
					Mode: v1alpha1.SessionMode(req.Mode), Model: req.Model, Prompt: req.Prompt,
				},
			}
			if promoted {
				previous := s.Spec.Size
				next := v1alpha1.SizeL
				if previous == v1alpha1.SizeS {
					next = v1alpha1.SizeM
				}
				s.Spec.SizeResize = &v1alpha1.SessionSizeResize{
					Previous: previous, Size: next, HomeUID: "fixture-home", Caller: "human/fixture",
					At: metav1.NewTime(time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)),
				}
			}
			server := &Server{}
			resizeView := view(s, true)
			server.attachResizeDetails(context.Background(), s, &resizeView, true, false)
			// The old agent-run asked for this view but knew only these fields.
			resizeView.ResourceSizing = nil
			for _, wire := range []any{req, view(s, false), view(s, true), resizeView} {
				if err := out.Encode(wire); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	want, err := os.ReadFile("testdata/" + fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(matrix.Bytes(), want) {
		t.Fatal("legacy session wire JSON changed")
	}
}
