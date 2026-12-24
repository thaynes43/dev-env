package controller

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

// These digests cover the complete JSON bytes emitted by 65e280bb, plus
// both template revisions. Each row covers one preset and launch mode.
func TestLegacyResourceRendering(t *testing.T) {
	tmpl := exampleTemplates(t)
	review, err := tmpl.ReviewRevision()
	if err != nil {
		t.Fatal(err)
	}
	var matrix bytes.Buffer
	fmt.Fprintln(&matrix, tmpl.Revision(), review)
	for _, size := range []v1alpha1.SizeClass{v1alpha1.SizeS, v1alpha1.SizeM, v1alpha1.SizeL} {
		for _, launch := range []struct {
			agent v1alpha1.AgentKind
			mode  v1alpha1.SessionMode
		}{
			{v1alpha1.AgentClaude, v1alpha1.ModeTask},
			{v1alpha1.AgentClaude, v1alpha1.ModeLocal},
			{v1alpha1.AgentClaude, v1alpha1.ModeRemote},
			{v1alpha1.AgentCodex, v1alpha1.ModeRemote},
		} {
			s := taskSession()
			s.Spec.Size, s.Spec.Agent, s.Spec.Mode = size, launch.agent, launch.mode
			if launch.mode != v1alpha1.ModeTask {
				s.Spec.Prompt, s.Spec.Limits = "", nil
			}
			if launch.agent == v1alpha1.AgentCodex {
				s.Spec.Model = "gpt-6-astra"
			}
			pod, err := buildPod(s, tmpl, "http://operator.example")
			if err != nil {
				t.Fatal(err)
			}
			claim, err := buildHomeClaim(s, tmpl)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&matrix, "%s %s %s %s %s\n", size, launch.agent, launch.mode, resourceJSONDigest(t, pod), resourceJSONDigest(t, claim))
		}
	}
	want, err := os.ReadFile("testdata/legacy-resource-rendering.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(matrix.Bytes(), want) {
		t.Fatalf("legacy rendering changed:\ngot:\n%s\nwant:\n%s", &matrix, want)
	}
}

func resourceJSONDigest(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
