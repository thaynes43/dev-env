package modelgate

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	kjson "sigs.k8s.io/json"
)

const maxBody = 4 << 20

var errInvalidRequest = errors.New("invalid or unsupported Claude Messages request")

type requestOptions struct {
	model     string
	maxOutput int64
	stream    bool
	count     bool
	metadata  bool
	betas     string
}

func modelPath(r *http.Request) (string, bool) {
	path := r.URL.EscapedPath()
	// SDK beta endpoints append this exact selector. The gateway selects
	// the upstream protocol itself and forwards no caller query parameters.
	if r.URL.IsAbs() || r.URL.ForceQuery || r.URL.RawQuery != "" && r.URL.RawQuery != "beta=true" ||
		(path != MessagesPath && path != CountPath) {
		return "", false
	}
	return path, true
}

func podBearer(r *http.Request) string {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return ""
	}
	scheme, value, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !validCredential(value, 8192) {
		return ""
	}
	return value
}

func validCredential(value string, maxLen int) bool {
	return value != "" && len(value) <= maxLen && strings.IndexFunc(value, func(r rune) bool {
		allowed := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-'
		return !allowed
	}) == -1
}

func requestBody(raw []byte, path string, header http.Header) (requestOptions, error) {
	var obj map[string]any
	strict, err := kjson.UnmarshalStrict(raw, &obj)
	if err != nil || len(strict) != 0 || !utf8.Valid(raw) || len(obj) == 0 {
		return requestOptions{}, errInvalidRequest
	}
	opts := requestOptions{count: path == CountPath}
	opts.model, _ = obj["model"].(string)
	if !validCredential(opts.model, 128) {
		return requestOptions{}, errInvalidRequest
	}
	for key, value := range obj {
		switch key {
		case "model", "stop_sequences", "temperature", "top_p", "top_k", "thinking", "tool_choice", "cache_control":
			// These do not enable new upstream services or change pricing.
		case "metadata":
			opts.metadata = true
		case "system":
			if !validSystem(value) {
				return requestOptions{}, errInvalidRequest
			}
		case "max_tokens":
			tokens, ok := value.(int64)
			if !ok || tokens <= 0 || tokens > MaxOutputTokens || opts.count {
				return requestOptions{}, errInvalidRequest
			}
			opts.maxOutput = tokens
		case "stream":
			stream, ok := value.(bool)
			if !ok || opts.count {
				return requestOptions{}, errInvalidRequest
			}
			opts.stream = stream
		case "messages":
			if !validMessages(value) {
				return requestOptions{}, errInvalidRequest
			}
		case "tools":
			if !clientTools(value) {
				return requestOptions{}, errInvalidRequest
			}
		case "output_config":
			out, ok := value.(map[string]any)
			if !ok || !onlyKeys(out, "effort") {
				return requestOptions{}, errInvalidRequest
			}
		case "service_tier":
			if tier, ok := value.(string); !ok || tier != "standard_only" {
				return requestOptions{}, errInvalidRequest
			}
		default:
			// This also refuses speed, inference_geo, mcp_servers,
			// container, safeguards and future unpriced API options.
			return requestOptions{}, errInvalidRequest
		}
	}
	if !opts.count && opts.maxOutput == 0 || obj["messages"] == nil {
		return requestOptions{}, errInvalidRequest
	}
	opts.betas, err = compatibleBetas(header.Values("Anthropic-Beta"))
	if err != nil {
		return requestOptions{}, err
	}
	return opts, nil
}

func onlyKeys(obj map[string]any, allowed ...string) bool {
	for key := range obj {
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

func clientTools(value any) bool {
	tools, ok := value.([]any)
	if !ok {
		return false
	}
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok || !onlyKeys(tool, "type", "name", "description", "input_schema", "cache_control") {
			return false
		}
		if kind, present := tool["type"]; present {
			if name, ok := kind.(string); !ok || name != "custom" {
				return false
			}
		}
	}
	return true
}

func validSystem(value any) bool {
	switch blocks := value.(type) {
	case string:
		return true
	case []any:
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok || block["type"] != "text" || !onlyKeys(block, "type", "text", "cache_control") {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func validMessages(value any) bool {
	messages, ok := value.([]any)
	if !ok {
		return false
	}
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok || !validContent(message["content"], false) {
			return false
		}
	}
	return true
}

func validContent(raw any, nested bool) bool {
	switch v := raw.(type) {
	case string:
		return true
	case []any:
		for _, part := range v {
			block, ok := part.(map[string]any)
			if !ok {
				return false
			}
			switch block["type"] {
			case "text", "thinking", "redacted_thinking", "tool_use":
			case "tool_result":
				if nested || block["content"] != nil && !validContent(block["content"], true) {
					return false
				}
			case "image", "document":
				// Permit inline content. An upstream file ID or URL would
				// allow the caller to use the workspace key for another resource.
				source, ok := block["source"].(map[string]any)
				if !ok || (source["type"] != "base64" && source["type"] != "text") {
					return false
				}
			default:
				return false
			}
		}
		return true
	default:
		return false
	}
}

func compatibleBetas(values []string) (string, error) {
	var forwarded []string
	for _, value := range values {
		for beta := range strings.SplitSeq(value, ",") {
			beta = strings.TrimSpace(beta)
			switch beta {
			case "claude-code-20250219", "effort-2025-11-24", "interleaved-thinking-2025-05-14",
				"context-1m-2025-08-07", "prompt-caching-2024-07-31", "extended-cache-ttl-2025-04-11",
				"prompt-caching-scope-2026-01-05", "model-context-window-exceeded-2025-08-26",
				"fine-grained-tool-streaming-2025-05-14", "token-counting-2024-11-01":
				forwarded = append(forwarded, beta)
			default:
				return "", errInvalidRequest
			}
		}
	}
	return strings.Join(forwarded, ","), nil
}
