package protocol

import "testing"

func TestCodexEffortPinnedModelManifest(t *testing.T) {
	models := map[string]string{
		"gpt-6.3-astra": "ultra", "gpt-6.2-sol": "ultra", "gpt-6.2-astra": "ultra",
		"gpt-6-astra": "ultra", "gpt-6.1-sol": "ultra", "gpt-6.1-terra": "ultra", "gpt-6-sol": "ultra",
		"gpt-5.6-sol": "ultra", "gpt-5.6-terra": "ultra",
		"gpt-6-luna": "max", "gpt-5.6-luna": "max", "gpt-5.5": "xhigh",
	}
	levels := []string{"", "low", "medium", "high", "xhigh", "max", "ultra", "ultracode", "none", "persistent"}
	for model, highest := range models {
		for _, effort := range levels {
			want := effort != "ultracode" && effort != "none" && effort != "persistent" && (effort != "ultra" || highest == "ultra") && (effort != "max" || highest != "xhigh")
			if got := ValidateCodexEffort(model, effort) == nil; got != want {
				t.Errorf("pinned manifest %s/%s accepted=%v, want %v", model, effort, got, want)
			}
		}
	}
	for _, alias := range []string{"sol", "luna", "terra", "gpt-6.1-terra-latest", "default", "gpt-6", "gpt-unknown-921"} {
		if ValidateCodexEffort(alias, "") == nil {
			t.Errorf("model alias %s received default effort authority", alias)
		}
	}
}

func TestCodexSessionExplicit63Astra(t *testing.T) {
	for _, model := range []string{"gpt-6.3-astra", "astra", "gpt-6.3", "gpt-6.3-astra-latest", "GPT-6.3-Astra", "gpt-6.3-astra "} {
		want := model == "gpt-6.3-astra"
		if got := ValidateCodexModel(model) == nil; got != want {
			t.Errorf("model %q accepted=%v, want %v", model, got, want)
		}
		s := Session{Name: "task", Repo: "demo", Agent: AgentCodex, Mode: ModeTask, Model: model, Effort: "medium", Prompt: "synthetic task"}
		if got := s.Validate() == nil; got != want {
			t.Errorf("session model %q accepted=%v, want %v", model, got, want)
		}
	}
}

func TestCodexSessionRejectsUnsupportedModelEffort(t *testing.T) {
	s := Session{Name: "task", Repo: "demo", Agent: AgentCodex, Mode: ModeTask, Model: "gpt-6-luna", Effort: "ultra", Prompt: "synthetic task"}
	if s.Validate() == nil {
		t.Fatal("protocol accepted a Luna ultra session")
	}
	s.Effort = "max"
	if err := s.Validate(); err != nil {
		t.Fatal("protocol refused the pinned Luna maximum", err)
	}
}

func TestCodexSessionExplicit62Models(t *testing.T) {
	for _, model := range []string{"gpt-6.2-sol", "gpt-6.2-astra", "gpt-unknown-921"} {
		s := Session{Name: "task", Repo: "demo", Agent: AgentCodex, Mode: ModeTask, Model: model, Effort: "medium", Prompt: "synthetic task"}
		if got := s.Validate() == nil; got != (model != "gpt-unknown-921") {
			t.Fatalf("%s accepted=%v", model, got)
		}
	}
}
