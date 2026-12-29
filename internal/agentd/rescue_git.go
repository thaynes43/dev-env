package agentd

import "context"

// imageGitPath is installed by the agent image's Debian git package.
const imageGitPath = "/usr/bin/git"

// rescueGitRunner pins Git for the complete rescue, including strict HOME,
// shared workspaces and bundle verification. Other users of the Git helpers
// keep their own runner.
type rescueGitRunner struct{ Runner }

func (r rescueGitRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name == "git" {
		c.Name = imageGitPath
	}
	return r.Runner.Run(ctx, c)
}

func (r rescueGitRunner) LookPath(name string) (string, error) {
	if name == "git" {
		return imageGitPath, nil
	}
	return r.Runner.LookPath(name)
}
