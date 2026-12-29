package protocol

import "slices"

// repositoryInstructions is the fixed set used by the agentd project
// launch and publish protection. Providers also have native discovery, and
// Codex accepts additional names from its mounted configuration.
var repositoryInstructions = []struct {
	name           string
	projectWrapper bool
	codexFallback  bool
}{
	{name: "AGENTS.md", projectWrapper: true},
	{name: "CLAUDE.md", projectWrapper: true, codexFallback: true},
	{name: "CLAUDE.local.md"},
	{name: "AGENTS.override.md"},
	{name: "REPO_RULES.md"},
}

func RepositoryInstructionNames() []string {
	names := make([]string, 0, len(repositoryInstructions))
	for _, file := range repositoryInstructions {
		names = append(names, file.name)
	}
	return names
}

func ProjectWrapperInstructionNames() []string {
	var names []string
	for _, file := range repositoryInstructions {
		if file.projectWrapper {
			names = append(names, file.name)
		}
	}
	return names
}

func CodexProjectFallbacks(configured []string) []string {
	fallbacks := slices.Clone(configured)
	for _, file := range repositoryInstructions {
		if file.codexFallback && !slices.Contains(fallbacks, file.name) {
			fallbacks = append(fallbacks, file.name)
		}
	}
	return fallbacks
}
