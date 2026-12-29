package protocol

import "slices"

const ClaudeRepositoryInstructions = "CLAUDE.md"

// RepositoryInstructionNames names provider-discovered instruction files and
// the default project rule fallback. Native Codex configurations may add
// further fallback names.
func RepositoryInstructionNames() []string {
	return []string{
		ClaudeRepositoryInstructions, "CLAUDE.local.md", "AGENTS.md", "AGENTS.override.md", "REPO_RULES.md",
	}
}

func CodexProjectFallbacks(configured []string) []string {
	fallbacks := slices.Clone(configured)
	if !slices.Contains(fallbacks, ClaudeRepositoryInstructions) {
		fallbacks = append(fallbacks, ClaudeRepositoryInstructions)
	}
	return fallbacks
}
