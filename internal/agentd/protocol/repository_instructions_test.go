package protocol

import (
	"slices"
	"testing"
)

func TestProjectLaunchAndPublishUseTheSameInstructionRegistry(t *testing.T) {
	const fixture = "fixture-rules.md"
	before := repositoryInstructions
	t.Cleanup(func() { repositoryInstructions = before })
	entry := repositoryInstructions[0]
	entry.name, entry.projectWrapper, entry.codexFallback = fixture, true, true
	repositoryInstructions = append(slices.Clone(before), entry)
	if !slices.Contains(RepositoryInstructionNames(), fixture) ||
		!slices.Contains(ProjectWrapperInstructionNames(), fixture) ||
		!slices.Contains(CodexProjectFallbacks(nil), fixture) {
		t.Fatal("a new project instruction name did not reach both launch and publish")
	}
}
