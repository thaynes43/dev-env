package agentd

import (
	"slices"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/modelgate"
)

func applyConfinedClaudeSettings(s Settings, sess protocol.Session, l *Launch, argv []string) []string {
	if !s.Confined {
		return argv
	}
	l.Unset = append(slices.Clone(unsetForRemote),
		"ANTHROPIC_CUSTOM_HEADERS", "ANTHROPIC_BETAS", "CLAUDE_CODE_EXTRA_BODY",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY", "CLAUDE_CODE_USE_MANTLE",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy")
	l.Env = append(l.Env, modelgate.ClaudeEnv(s.Getenv(modelgate.AnthropicBaseURL), s.APICAFile, sess.Model)...)
	return append(argv, "--settings", modelgate.ClaudeSettings(modelgate.PodTokenFile))
}
