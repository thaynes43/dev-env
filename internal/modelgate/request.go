package modelgate

import (
	"crypto/sha256"
	"encoding/json"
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
	model        string
	maxOutput    int64
	stream       bool
	count        bool
	betas        string
	estimate     InputEstimate
	conversation [sha256.Size]byte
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
	opts := requestOptions{count: path == CountPath, estimate: InputEstimate{BodyTokens: int64(len(raw)+2) / 3}}
	opts.model, _ = obj["model"].(string)
	if !validCredential(opts.model, 128) {
		return requestOptions{}, errInvalidRequest
	}
	for key, value := range obj {
		switch key {
		case "model", "stop_sequences", "temperature", "top_p", "top_k", "thinking", "tool_choice":
			// These do not enable new upstream services or change pricing.
		case "cache_control":
			opts.estimate.observeCache(value)
		case "metadata":
			// Stripped before forwarding.
		case "system":
			if !validSystem(value, &opts.estimate) {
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
			if !validMessages(value, &opts.estimate) {
				return requestOptions{}, errInvalidRequest
			}
		case "tools":
			if !clientTools(value, &opts.estimate) {
				return requestOptions{}, errInvalidRequest
			}
		case "output_config":
			out, ok := value.(map[string]any)
			if !ok || !onlyKeys(out, "effort") {
				return requestOptions{}, errInvalidRequest
			}
		case "service_tier":
			if opts.count || value != "standard_only" {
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
	if messages, _ := obj["messages"].([]any); !opts.count && len(messages) > 0 {
		prompt, err := json.Marshal([2]any{obj["system"], messages[0]})
		if err != nil {
			return requestOptions{}, errInvalidRequest
		}
		opts.conversation = sha256.Sum256(prompt)
	}
	opts.betas, err = compatibleBetas(header.Values("Anthropic-Beta"))
	if err != nil {
		return requestOptions{}, err
	}
	return opts, nil
}

func (e *InputEstimate) observeCache(raw any) {
	if control, ok := raw.(map[string]any); ok {
		e.Cache = true
		e.Hour = e.Hour || control["ttl"] == "1h"
	}
}

func upstreamBody(raw []byte, count bool) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	delete(fields, "metadata")
	if !count {
		fields["service_tier"] = json.RawMessage(`"standard_only"`)
	}
	return json.Marshal(fields)
}

func onlyKeys(obj map[string]any, allowed ...string) bool {
	for key := range obj {
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

func clientTools(value any, estimate *InputEstimate) bool {
	tools, ok := value.([]any)
	if !ok {
		return false
	}
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok || !onlyKeys(tool, "type", "name", "description", "input_schema", "cache_control") {
			return false
		}
		estimate.observeCache(tool["cache_control"])
		if kind, present := tool["type"]; present {
			if name, ok := kind.(string); !ok || name != "custom" {
				return false
			}
		}
	}
	return true
}

func validSystem(value any, estimate *InputEstimate) bool {
	switch blocks := value.(type) {
	case string:
		return true
	case []any:
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok || block["type"] != "text" || !onlyKeys(block, "type", "text", "cache_control") {
				return false
			}
			estimate.observeCache(block["cache_control"])
		}
		return true
	default:
		return false
	}
}

func validMessages(value any, estimate *InputEstimate) bool {
	messages, ok := value.([]any)
	if !ok {
		return false
	}
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok || !onlyKeys(message, "role", "content") || !validContent(message["content"], false, estimate) {
			return false
		}
	}
	return true
}

func validContent(raw any, nested bool, estimate *InputEstimate) bool {
	switch v := raw.(type) {
	case string:
		return true
	case []any:
		for _, part := range v {
			block, ok := part.(map[string]any)
			if !ok {
				return false
			}
			estimate.observeCache(block["cache_control"])
			switch block["type"] {
			case "text", "thinking", "redacted_thinking", "tool_use":
			case "tool_result":
				if nested || block["content"] != nil && !validContent(block["content"], true, estimate) {
					return false
				}
			case "image":
				source, ok := block["source"].(map[string]any)
				if !ok || source["type"] != "base64" || !onlyKeys(source, "type", "media_type", "data") ||
					!onlyKeys(block, "type", "source", "cache_control") {
					return false
				}
				estimate.Images++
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
