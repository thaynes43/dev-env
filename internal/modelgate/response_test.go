package modelgate

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEstimateCountsInlineImagesAndCacheTTL(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-6","max_tokens":64000,"system":[{"type":"text","text":"fixture","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA"}},{"type":"tool_result","tool_use_id":"fixture","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA"},"cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}]}`)
	opts, err := requestBody(body, MessagesPath, nil)
	if err != nil || opts.estimate.Images != 2 || !opts.estimate.Cache || !opts.estimate.Hour || opts.maxOutput != 64_000 {
		t.Fatal("estimate did not count a top-level and a nested image or the highest TTL")
	}
	want := int64(200_000 + 2*4784 + 5000)
	opts.estimate.Floor = 200_000
	if opts.estimate.Tokens() != want {
		t.Fatal("estimate did not apply the conversation's last measured input")
	}
	ceiling := opts.estimate
	ceiling.Floor = 1_000_000
	if ceiling.Tokens() != 1_000_000 {
		t.Fatal("estimate did not apply last input tokens or the context cap")
	}
	cost, ok := opts.estimate.Cost(opts.model, want, opts.maxOutput)
	if !ok || cost != (want*8000+64_000*20_000)*11/10 {
		t.Fatal("estimate omitted the one-hour or US multiplier")
	}
	for _, changed := range []string{
		strings.Replace(string(body), "64000", "64001", 1),
		strings.Replace(string(body), `"type":"image"`, `"type":"document"`, 1),
		strings.Replace(string(body), `"type":"base64"`, `"type":"url"`, 1),
		strings.Replace(string(body), `"type":"base64"`, `"type":"file"`, 1),
		strings.Replace(string(body), `"type":"base64"`, `"type":"base64","file_id":"fixture"`, 1),
	} {
		if _, err := requestBody([]byte(changed), MessagesPath, nil); err == nil {
			t.Fatal("an unsupported output limit or content source passed the gate")
		}
	}
}

func TestModelGateSuccessfulThinkingBytesAndExactSecretScrub(t *testing.T) {
	const reasoning = `{"type":"content_block_delta", "delta": {"type":"thinking_delta","thinking":"Add basic validation and ops_total < ` + "\u200d" + `. eyJaaaa.aaaa.aaaa sk-ant-fixture-is-model-data"}}`
	raw := []byte(reasoning)
	obj, ok := decodeObject(raw)
	clean, err := cleanResponse(raw, obj, []string{testKey}, false)
	if !ok || err != nil || !bytes.Equal(clean, raw) {
		t.Fatal("successful thinking bytes were rewritten")
	}
	withKey := []byte(strings.Replace(reasoning, "Add basic validation", strings.Replace(testKey, "s", `\u0073`, 1), 1))
	obj, ok = decodeObject(withKey)
	clean, err = cleanResponse(withKey, obj, []string{testKey}, false)
	if !ok || err != nil || bytes.Contains(clean, []byte(testKey)) || !bytes.Contains(clean, []byte("[redacted]")) ||
		!bytes.Contains(clean, []byte("ops_total")) {
		t.Fatal("success did not scrub only the decoded exact secret")
	}
	joined := []byte(strings.TrimSuffix(reasoning, "}") + `,"echo":"` + testKey + `"}`)
	obj, ok = decodeObject(joined)
	clean, err = cleanResponse(joined, obj, []string{testKey}, false)
	if !ok || err != nil || !bytes.Equal(clean, bytes.ReplaceAll(joined, []byte(testKey), []byte("[redacted]"))) {
		t.Fatal("scrubbing a nearby secret changed the signed frame's encoding")
	}
	obj, _ = decodeObject(raw)
	clean, _ = cleanResponse(raw, obj, nil, true)
	if bytes.Contains(clean, []byte("ops_total")) {
		t.Fatal("an error could carry a secret-shaped string")
	}
}

func TestModelGatePartialStreamBillsMeasuredInputAtUSPrice(t *testing.T) {
	raw := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":12,"cache_creation_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":10},"cache_read_input_tokens":7,"output_tokens":0,"inference_geo":"us"}}}

event: content_block_delta
data: {"type":"content_block_delta", "delta":{"type":"thinking_delta","thinking":"ops_total"}}

`
	res := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(raw))}
	w := httptest.NewRecorder()
	usage := streamResponse(t.Context(), w, res, requestOptions{maxOutput: 64_000}, []string{testKey})
	if usage == nil || *usage != (Usage{Input: 12, Output: 64_000, CacheWrite: 30, HourWrites: 10, CacheRead: 7, US: true}) {
		t.Fatal("incomplete stream lost its measured input or output bound")
	}
	cost, ok := ActualCost(testModel, 64_000, *usage)
	if !ok || cost != (12*4000+20*5000+10*8000+7*200+64_000*20_000)*11/10 {
		t.Fatal("partial stream lost the US usage multiplier")
	}
	if !strings.Contains(w.Body.String(), `{"type":"content_block_delta", "delta":{"type":"thinking_delta","thinking":"ops_total"}}`) {
		t.Fatal("the stream changed the thinking frame")
	}
}

func TestModelGateCompleteStreamErrorBeforeStartCostsZero(t *testing.T) {
	raw := "event: error\ndata: " + `{"type":"error","error":{"type":"overloaded_error","message":"fixture ops_only"}}` + "\n\n"
	res := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(raw))}
	w := httptest.NewRecorder()
	usage := streamResponse(t.Context(), w, res, requestOptions{maxOutput: 64_000}, []string{testKey})
	if usage == nil || *usage != (Usage{}) || strings.Contains(w.Body.String(), "ops_only") {
		t.Fatal("the complete pre-start error did not settle at zero with a scrubbed message")
	}
}

func TestModelGateResponseCapDependsOnOutput(t *testing.T) {
	sample := strings.Repeat("x", 9<<20)
	if _, err := readBounded(strings.NewReader(sample), responseLimit(1)); err == nil {
		t.Fatal("a tiny output request admitted a large response")
	}
	if _, err := readBounded(strings.NewReader(sample), responseLimit(64_000)); err != nil {
		t.Fatal("a full output request was unexpectedly capped at 8 MiB")
	}
	if responseLimit(64_000) > 32<<20 || responseLimit(1_000_000) != 32<<20 {
		t.Fatal("the response bound can exceed 32 MiB")
	}
	stream := smokeStream(testModel, "end_turn", map[string]any{"type": "text", "text": sample[:(1<<20)+(256<<10)]})
	for _, output := range []int64{1, 64_000} {
		w := httptest.NewRecorder()
		res := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream))}
		streamResponse(t.Context(), w, res, requestOptions{maxOutput: output}, nil)
		if strings.Contains(w.Body.String(), "message_stop") != (output == 64_000) {
			t.Fatal("stream frame size did not follow the requested output limit")
		}
	}
}
