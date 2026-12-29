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
	"time"

	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/internal/credentialredact"
)

const maxResponse = 8 << 20
const maxEvent = 1 << 20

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
func scrubValue(value any, secrets []string) any {
	switch v := value.(type) {
	case string:
		return credentialredact.Scrub(v, secrets...)
	case map[string]any:
		clean := make(map[string]any, len(v))
		for key, child := range v {
			clean[credentialredact.Scrub(key, secrets...)] = scrubValue(child, secrets)
		}
		return clean
	case []any:
		for i, child := range v {
			v[i] = scrubValue(child, secrets)
		}
	}
	return value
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
	if tier := u["service_tier"]; tier != nil && tier != "standard" ||
		u["inference_geo"] != nil && u["inference_geo"] != "global" {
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
	body, err := readBounded(res.Body, maxResponse)
	obj, ok := decodeObject(body)
	if err != nil || !ok {
		code := http.StatusBadGateway
		proxyError(w, code, "invalid model provider response")
		return code, nil
	}
	var usage *Usage
	if res.StatusCode == http.StatusOK {
		if opts.count {
			if n, ok := obj["input_tokens"].(int64); ok && n >= 0 && n <= MaxInputTokens {
				usage = &Usage{Input: n}
			}
		} else if u, ok := readUsage(obj["usage"], Usage{}, true); ok {
			usage = &u
		}
	}
	data, err := json.Marshal(scrubValue(obj, secrets))
	if err != nil {
		proxyError(w, http.StatusBadGateway, "invalid model provider response")
		return http.StatusBadGateway, nil
	}
	setWriteDeadline(w)
	copyRetryHeaders(w.Header(), res.Header)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.StatusCode)
	if _, err := w.Write(data); err != nil {
		return res.StatusCode, nil
	}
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
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(3 * time.Second))
}

func streamResponse(ctx context.Context, w http.ResponseWriter, res *http.Response, secrets []string) *Usage {
	scan := bufio.NewScanner(io.LimitReader(res.Body, maxResponse+1))
	scan.Buffer(make([]byte, 16<<10), maxEvent)
	var data bytes.Buffer
	var event string
	var usage Usage
	started, delta, usageOK := false, false, true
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
				credentialredact.Scrub(event, secrets...) != event {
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
			case "message_delta":
				if !started {
					return nil
				}
				var ok bool
				usage, ok = readUsage(obj["usage"], usage, false)
				usageOK = usageOK && ok
				delta = true
			}
			body, err := json.Marshal(scrubValue(obj, secrets))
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
