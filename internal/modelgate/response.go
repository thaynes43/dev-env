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

const maxEvent = 1 << 20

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
	changed := false
	clean := scrubValue(obj, func(s string) string {
		for _, secret := range secrets {
			if secret != "" && strings.Contains(s, secret) {
				changed = true
				s = strings.ReplaceAll(s, secret, "[redacted]")
			}
		}
		return s
	})
	if changed {
		return json.Marshal(clean)
	}
	return raw, nil
}

func readUsage(value any, previous Usage, inputRequired bool) (Usage, bool) {
	u, ok := value.(map[string]any)
	if !ok {
		return Usage{}, false
	}
	hasInput := u["input_tokens"] != nil
	if inputRequired && !hasInput || u["output_tokens"] == nil {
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
		// use the costlier TTL for the unclassified writes.
		previous.HourWrites = previous.CacheWrite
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

func plainResponse(w http.ResponseWriter, res *http.Response, opts requestOptions, secrets []string) (int, *Usage) {
	body, err := readBounded(res.Body, responseLimit(opts.maxOutput))
	obj, ok := decodeObject(body)
	if err != nil || !ok {
		code := http.StatusBadGateway
		proxyError(w, code, "invalid model provider response")
		return code, nil
	}
	var usage *Usage
	success := res.StatusCode == http.StatusOK
	if success {
		if opts.count {
			if n, ok := obj["input_tokens"].(int64); ok && n >= 0 && n <= MaxInputTokens {
				usage = &Usage{Input: n}
			}
		} else if u, ok := readUsage(obj["usage"], Usage{}, true); ok {
			usage = &u
		}
	} else if _, ok := obj["error"].(map[string]any); obj["type"] == "error" && ok {
		// The caller verified the workspace and read the complete error.
		usage = &Usage{}
	}
	data, err := cleanResponse(body, obj, secrets, !success)
	if err != nil {
		proxyError(w, http.StatusBadGateway, "invalid model provider response")
		return http.StatusBadGateway, nil
	}
	setWriteDeadline(w)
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

func setWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(WriteTimeout))
}

func streamResponse(ctx context.Context, w http.ResponseWriter, res *http.Response, opts requestOptions, secrets []string) (measured *Usage) {
	left := &io.LimitedReader{R: res.Body, N: responseLimit(opts.maxOutput)}
	scan := bufio.NewScanner(left)
	scan.Buffer(make([]byte, 16<<10), maxEvent)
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
			if data.Len()+len(line) > maxEvent {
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
				usage, usageOK = readUsage(message["usage"], Usage{}, true)
				if usageOK {
					latest := usage
					latest.Output = opts.maxOutput
					partial = &latest
				}
			case "message_delta":
				if !started {
					return nil
				}
				next, ok := readUsage(obj["usage"], usage, false)
				usageOK = usageOK && ok
				if usageOK {
					usage = next
					latest := usage
					latest.Output = opts.maxOutput
					partial = &latest
				}
				delta = true
			}
			body, err := cleanResponse(bytes.TrimSuffix(data.Bytes(), []byte{'\n'}), obj, secrets, event == "error")
			if err != nil || ctx.Err() != nil {
				return nil
			}
			setWriteDeadline(w)
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, body); err != nil || response.Flush() != nil {
				return nil
			}
			switch event {
			case "error":
				return nil
			case "message_stop":
				if started && delta && usageOK && ctx.Err() == nil {
					return &usage
				}
				return nil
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
