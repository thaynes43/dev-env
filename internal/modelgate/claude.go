package modelgate

import (
	"encoding/json"
	"strconv"
	"strings"
)

// ClaudeSettings is passed with --settings. Claude's documented apiKeyHelper
// sends the projected value in the bearer header and reopens the file after its
// short cache expires. The JSON itself never holds any credential.
func ClaudeSettings(tokenFile string) string {
	quoted := "'" + strings.ReplaceAll(tokenFile, "'", "'\\''") + "'"
	settings := struct {
		APIKeyHelper          string `json:"apiKeyHelper"`
		SkipWebFetchPreflight bool   `json:"skipWebFetchPreflight"`
	}{APIKeyHelper: "/bin/cat -- " + quoted, SkipWebFetchPreflight: true}
	raw, _ := json.Marshal(settings)
	return string(raw)
}

func ClaudeEnv(baseURL, caFile, model string) []string {
	timeout := strconv.FormatInt(CallTimeout.Milliseconds(), 10)
	return []string{
		AnthropicBaseURL + "=" + baseURL,
		"NODE_EXTRA_CA_CERTS=" + caFile,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL=" + model,
		"CLAUDE_CODE_API_KEY_HELPER_TTL_MS=5000",
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS=" + strconv.Itoa(ClaudeMaxOutput),
		"CLAUDE_CODE_MAX_RETRIES=15",
		"API_TIMEOUT_MS=" + timeout,
		"CLAUDE_STREAM_FIRST_BYTE_TIMEOUT_MS=" + timeout,
		"CLAUDE_STREAM_IDLE_TIMEOUT_MS=" + timeout,
		"CLAUDE_BYTE_STREAM_IDLE_TIMEOUT_MS=" + timeout,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_TELEMETRY=1",
		"CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1",
		"CLAUDE_CODE_DISABLE_MODEL_ACCESS_FALLBACK=1",
		"CLAUDE_CODE_ATTRIBUTION_HEADER=0",
		"ENABLE_TOOL_SEARCH=false",
	}
}
