package modelgate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/internal/credentialredact"
)

func responseLimit(maxOutput int64) int64 {
	return min(32<<20, (1<<20)+maxOutput*512)
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, errors.New("incomplete or oversized model response")
	}
	return body, nil
}

func decodeObject(raw []byte) (map[string]any, bool) {
	var obj map[string]any
	strict, err := kjson.UnmarshalStrict(raw, &obj)
	return obj, err == nil && len(strict) == 0 && obj != nil
}

func isProviderError(obj map[string]any) bool {
	_, ok := obj["error"].(map[string]any)
	return obj["type"] == "error" && ok
}

// scrubValue works on decoded JSON, so a provider error cannot bypass the
// scrubber by using JSON escapes. Rebuild objects so keys are scrubbed as well.
func scrubValue(value any, scrub func(string) string) any {
	switch v := value.(type) {
	case string:
		return scrub(v)
	case map[string]any:
		clean := make(map[string]any, len(v))
		for key, child := range v {
			clean[scrub(key)] = scrubValue(child, scrub)
		}
		return clean
	case []any:
		for i, child := range v {
			v[i] = scrubValue(child, scrub)
		}
	}
	return value
}

func cleanResponse(raw []byte, obj map[string]any, secrets []string, pattern bool) ([]byte, error) {
	if pattern {
		return json.Marshal(scrubValue(obj, func(s string) string { return credentialredact.Scrub(s, secrets...) }))
	}
	// The caller already validated the JSON. Rewrite only affected string
	// literals so even adjacent signed thinking bytes keep their encoding.
	var clean bytes.Buffer
	last := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		start := i
		escaped := false
		for i++; raw[i] != '"'; i++ {
			if raw[i] == '\\' {
				i++
				escaped = true
			}
		}
		original := string(raw[start+1 : i])
		if escaped {
			if err := json.Unmarshal(raw[start:i+1], &original); err != nil {
				return nil, err
			}
		}
		redacted := original
		for _, secret := range secrets {
			if secret != "" {
				redacted = strings.ReplaceAll(redacted, secret, "[redacted]")
			}
		}
		if redacted != original {
			data, _ := json.Marshal(redacted)
			_, _ = clean.Write(raw[last:start])
			_, _ = clean.Write(data)
			last = i + 1
		}
	}
	if last == 0 {
		return raw, nil
	}
	_, _ = clean.Write(raw[last:])
	return clean.Bytes(), nil
}

func readUsage(value any, previous Usage, inputRequired, outputRequired, hourAllowed bool) (Usage, bool) {
	u, ok := value.(map[string]any)
	if !ok {
		return Usage{}, false
	}
	hasInput := u["input_tokens"] != nil
	if inputRequired && !hasInput || outputRequired && u["output_tokens"] == nil {
		return Usage{}, false
	}
	previousWrite := previous.CacheWrite
	for name, dst := range map[string]*int64{
		"input_tokens": &previous.Input, "output_tokens": &previous.Output,
		"cache_creation_input_tokens": &previous.CacheWrite, "cache_read_input_tokens": &previous.CacheRead,
	} {
		if raw, present := u[name]; present && raw != nil {
			n, ok := raw.(int64)
			if !ok || n < 0 || n > MaxInputTokens {
				return Usage{}, false
			}
			*dst = n
		}
	}
	if raw := u["cache_creation"]; raw != nil {
		creation, ok := raw.(map[string]any)
		five, fiveOK := creation["ephemeral_5m_input_tokens"].(int64)
		hour, hourOK := creation["ephemeral_1h_input_tokens"].(int64)
		if !ok || !fiveOK || !hourOK || five < 0 || hour < 0 || five > MaxInputTokens || hour > MaxInputTokens ||
			five+hour != previous.CacheWrite {
			return Usage{}, false
		}
		previous.HourWrites = hour
	} else if u["cache_creation_input_tokens"] != nil && (inputRequired || previousWrite != previous.CacheWrite) {
		// Some events give only the aggregate. When its split is unknown,
		// use the costliest TTL that the request could apply.
		previous.HourWrites = 0
		if hourAllowed {
			previous.HourWrites = previous.CacheWrite
		}
	}
	if tier := u["service_tier"]; tier != nil && tier != "standard" {
		return Usage{}, false
	}
	switch u["inference_geo"] {
	case nil:
	case "global":
		previous.US = false
	case "us":
		previous.US = true
	default:
		return Usage{}, false
	}
	if raw := u["server_tool_use"]; raw != nil {
		tools, ok := raw.(map[string]any)
		if !ok {
			return Usage{}, false
		}
		for _, n := range tools {
			if n != int64(0) {
				return Usage{}, false
			}
		}
	}
	return previous, true
}

func plainResponse(ctx context.Context, w http.ResponseWriter, res *http.Response, opts requestOptions, secrets []string) (int, *Usage) {
	body, err := readBounded(res.Body, responseLimit(opts.maxOutput))
	obj, ok := decodeObject(body)
	if err != nil || !ok {
		if ctx.Err() != nil {
			return proxyCanceled(w, ctx), nil
		}
		proxyError(w, http.StatusBadGateway, "invalid model provider response")
		return http.StatusBadGateway, nil
	}
	var usage *Usage
	providerError := isProviderError(obj)
	if res.StatusCode >= http.StatusBadRequest && !providerError {
		if ctx.Err() != nil {
			return proxyCanceled(w, ctx), nil
		}
		proxyError(w, http.StatusBadGateway, "invalid model provider error")
		return http.StatusBadGateway, nil
	}
	success := res.StatusCode == http.StatusOK && !providerError
	if success {
		if opts.count {
			if n, ok := obj["input_tokens"].(int64); ok && n >= 0 && n <= MaxInputTokens {
				usage = &Usage{Input: n}
			}
		} else if u, ok := readUsage(obj["usage"], Usage{}, true, true, opts.estimate.Hour); ok {
			usage = &u
		}
	} else if providerError {
		// The complete error came from the fixed TLS upstream.
		usage = &Usage{}
	}
	if ctx.Err() != nil {
		return proxyCanceled(w, ctx), usage
	}
	data, err := cleanResponse(body, obj, secrets, !success)
	if err != nil {
		proxyError(w, http.StatusBadGateway, "invalid model provider response")
		return http.StatusBadGateway, nil
	}
	setWriteDeadline(ctx, w)
	copyRetryHeaders(w.Header(), res.Header)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(data)
	return res.StatusCode, usage
}

func copyRetryHeaders(dst, src http.Header) {
	if value, err := strconv.ParseUint(src.Get("Retry-After"), 10, 16); err == nil {
		dst.Set("Retry-After", strconv.FormatUint(value, 10))
	}
	if value := src.Get("X-Should-Retry"); value == "true" || value == "false" {
		dst.Set("X-Should-Retry", value)
	}
}

func setWriteDeadline(ctx context.Context, w http.ResponseWriter) {
	deadline := time.Now().Add(WriteTimeout)
	if cutoff, ok := ctx.Deadline(); ok {
		deadline = minTime(deadline, cutoff)
	}
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
}

func streamResponse(ctx context.Context, w http.ResponseWriter, res *http.Response, opts requestOptions, secrets []string) (measured *Usage) {
	left := &io.LimitedReader{R: res.Body, N: responseLimit(opts.maxOutput)}
	eventLimit := int(min(left.N, 4<<20))
	scan := bufio.NewScanner(left)
	scan.Buffer(make([]byte, 16<<10), eventLimit)
	var data bytes.Buffer
	var event string
	var usage Usage
	started, delta, usageOK := false, false, true
	var partial *Usage
	defer func() {
		if measured == nil {
			measured = partial
		}
	}()
	response := http.NewResponseController(w)
	copyRetryHeaders(w.Header(), res.Header)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	for scan.Scan() {
		if ctx.Err() != nil {
			return nil
		}
		line := scan.Bytes()
		switch {
		case bytes.HasPrefix(line, []byte("event:")):
			event = string(bytes.TrimSpace(line[len("event:"):]))
		case bytes.HasPrefix(line, []byte("data:")):
			if data.Len()+len(line) > eventLimit {
				return nil
			}
			_, _ = data.Write(bytes.TrimSpace(line[len("data:"):]))
			_ = data.WriteByte('\n')
		case len(line) == 0 && data.Len() != 0:
			obj, ok := decodeObject(data.Bytes())
			if !ok || !validCredential(event, 64) || obj["type"] != event ||
				!streamEvent(event) {
				return nil
			}
			switch event {
			case "message_start":
				message, ok := obj["message"].(map[string]any)
				if started || !ok {
					return nil
				}
				started = true
				usage, usageOK = readUsage(message["usage"], Usage{}, true, false, opts.estimate.Hour)
				if usageOK {
					latest := usage
					latest.Output = opts.maxOutput
					partial = &latest
				}
			case "message_delta":
				if !started {
					return nil
				}
				next, ok := readUsage(obj["usage"], usage, false, true, opts.estimate.Hour)
				usageOK = usageOK && ok
				if usageOK {
					usage = next
					latest := usage
					latest.Output = opts.maxOutput
					partial = &latest
				}
				delta = true
			case "error":
				if !started && isProviderError(obj) {
					measured = &Usage{}
				}
			}
			if event == "message_stop" && started && delta && usageOK {
				measured = &usage
			}
			body, err := cleanResponse(bytes.TrimSuffix(data.Bytes(), []byte{'\n'}), obj, secrets, event == "error")
			if err != nil || ctx.Err() != nil {
				return measured
			}
			setWriteDeadline(ctx, w)
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, bytes.ReplaceAll(body, []byte("\n"), []byte("\ndata: "))); err != nil || response.Flush() != nil {
				return measured
			}
			switch event {
			case "error":
				return measured
			case "message_stop":
				return measured
			}
			data.Reset()
			event = ""
		case len(line) == 0:
			event = ""
		}
	}
	return nil
}

func streamEvent(event string) bool {
	switch event {
	case "message_start", "message_delta", "message_stop", "content_block_start",
		"content_block_delta", "content_block_stop", "ping", "error":
		return true
	default:
		return false
	}
}
