package agentd

import (
	"slices"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/modelgate"
)

func TestConfinedClaudeLaunchAndResumeUseOnlyTheGate(t *testing.T) {
	s, sess, ws := launchFixture(t)
	s.Confined, sess.Model = true, "claude-sonnet-5-6"
	s.APITokenFile, s.APICAFile = "/run/fixture/operator.token", "/run/fixture/gate.pem"
	s.Getenv = envOf(map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "synthetic-do-not-use"})
	if _, err := BuildLaunch(s, sess, ws, "first", rescueNow); err == nil {
		t.Fatal("confined launch used an inherited login without a gate")
	}
	s.Getenv = envOf(map[string]string{modelgate.AnthropicBaseURL: "https://gate.example.invalid"})
	first, err := BuildLaunch(s, sess, ws, "first", rescueNow)
	if err != nil {
		t.Fatal(err)
	}
	resume, err := BuildResume(s, sess, ws, first, "resume", rescueNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []Launch{first, resume} {
		idx := slices.Index(l.Argv, "--settings")
		if idx < 0 || idx+1 >= len(l.Argv) || l.Argv[idx+1] != modelgate.ClaudeSettings(modelgate.PodTokenFile) ||
			!slices.Contains(l.Env, "ANTHROPIC_DEFAULT_HAIKU_MODEL="+sess.Model) ||
			!slices.Contains(l.Env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS=32000") ||
			!slices.Contains(l.Env, "CLAUDE_CODE_MAX_RETRIES=15") ||
			!slices.Contains(l.Env, "API_TIMEOUT_MS=1200000") ||
			!slices.Contains(l.Env, "CLAUDE_STREAM_FIRST_BYTE_TIMEOUT_MS=1200000") ||
			!slices.Contains(l.Env, "CLAUDE_STREAM_IDLE_TIMEOUT_MS=1200000") ||
			!slices.Contains(l.Env, "CLAUDE_BYTE_STREAM_IDLE_TIMEOUT_MS=1200000") {
			t.Fatal("confined launch omitted the gate auth, model pin, retry limit or timeouts")
		}
		env := strings.Join(agentEnv([]string{
			"CLAUDE_CODE_OAUTH_TOKEN=remove", "ANTHROPIC_API_KEY=remove",
			"ANTHROPIC_AUTH_TOKEN=remove", "HTTPS_PROXY=remove",
		}, l), "\n")
		if strings.Contains(env, "=remove") || !strings.Contains(env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1") {
			t.Fatal("confined launch inherited an alternate credential or network setting")
		}
	}
	sess.Agent = protocol.AgentCodex
	if _, err := BuildLaunch(s, sess, ws, "first", rescueNow); err == nil {
		t.Fatal("confined Codex started while the gate only serves Claude")
	}
}
