package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// The full request and response lines were captured from 65e280bb.
func TestLegacyResourceWire(t *testing.T) {
	var matrix bytes.Buffer
	out := json.NewEncoder(&matrix)
	for _, size := range []string{"S", "M", "L"} {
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
			server := &Server{}
			resizeView := view(s, true)
			server.attachResizeDetails(context.Background(), s, &resizeView)
			for _, wire := range []any{req, view(s, false), view(s, true), resizeView} {
				if err := out.Encode(wire); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	want, err := os.ReadFile("testdata/legacy-resource-wire.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(matrix.Bytes(), want) {
		t.Fatal("legacy session wire JSON changed")
	}
}
