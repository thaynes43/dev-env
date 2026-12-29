package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/modelgate"
)

const (
	proofModel     = "claude-opus-5-6"
	proofWorkspace = "wrkspc_disposable_fixture"
	proofAPIKey    = "sk-ant-api03-SYNTHETIC_MODEL_GATE_KEY"
)

func spendDuetBudget(t *testing.T, f *fixture, daily, weekly int64) {
	t.Helper()
	cm, entry, err := f.srv.readModelLedger(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	entry.advance(f.now)
	*entry.Spend.Daily, *entry.Spend.Weekly = daily, weekly
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	cm.Data[modelLedgerKey] = string(raw)
	f.mustUpdate(cm)
}

func TestDuetSpentOrMissingModelBudgetRefusesUnchargedStarts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		configure func(*testing.T, *fixture)
	}{
		{"daily", 429, func(t *testing.T, f *fixture) { spendDuetBudget(t, f, f.srv.ModelGate.Daily, f.srv.ModelGate.Daily) }},
		{"weekly", 429, func(t *testing.T, f *fixture) { spendDuetBudget(t, f, 0, f.srv.ModelGate.Weekly) }},
		{"missing", 503, func(t *testing.T, f *fixture) {
			cm, _ := currentDuetLedger(t, f)
			delete(cm.Data, modelLedgerKey)
			f.mustUpdate(cm)
		}},
		{"unreadable", 503, func(t *testing.T, f *fixture) {
			cm, _ := currentDuetLedger(t, f)
			cm.Data[modelLedgerKey] = `{"schema":"dev-env.duet-models.v1"}`
			f.mustUpdate(cm)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := readyDuetFixture(t, duetPolicy())
			tc.configure(t, f)
			before, _ := currentDuetLedger(t, f)
			reply := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest())
			wantDuetStartReason(t, reply, tc.status, apiv1.ReasonStartNotCharged)
			after, _ := currentDuetLedger(t, f)
			if before.ResourceVersion != after.ResourceVersion {
				t.Fatal("refused start wrote a charge")
			}
		})
	}
}

type modelRoundTrip func(*http.Request) (*http.Response, error)

func (f modelRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type modelAudit struct {
	sync.Mutex
	out bytes.Buffer
}

func (a *modelAudit) Write(p []byte) (int, error) {
	a.Lock()
	defer a.Unlock()
	return a.out.Write(p)
}

func (a *modelAudit) String() string {
	a.Lock()
	defer a.Unlock()
	return a.out.String()
}

type modelProof struct {
	f                            *fixture
	clock                        atomic.Int64
	tokens                       []string
	sessions                     []*v1alpha1.AgentSession
	pods                         []*corev1.Pod
	audit                        modelAudit
	gate                         *httptest.Server
	transport                    http.RoundTripper
	upCalls                      atomic.Int64
	ended                        chan struct{}
	ownToken, tokenFile, keyFile string
}

func newModelProof(t *testing.T) *modelProof {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	policy := duetPolicy()
	local := now.In(duetLocation)
	policy.Spec.StartWindow.From, policy.Spec.StartWindow.To = local.Add(-time.Hour).Format("15:04"), local.Add(time.Hour).Format("15:04")
	f := liveDuetFixture(t, policy)
	p := &modelProof{f: f, ended: make(chan struct{}, 2)}
	f.now = now
	p.clock.Store(now.Unix())
	f.srv.Now = func() time.Time { return time.Unix(p.clock.Load(), 0) }
	k8s, err := kubernetes.NewForConfig(envConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	l := &live{t: t, cs: k8s}
	for _, ref := range []string{f.srv.Policy.SessionNamespace + "/" + controller.ServiceAccountName, modelgate.ServiceAccount} {
		ns, name, _ := strings.Cut(ref, "/")
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
		if err := f.c.Create(t.Context(), account); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.c.Delete(context.Background(), account); err != nil {
				t.Error(err)
			}
		})
	}
	for range 2 {
		s := createDuet(t, f, duetRequest())
		var sess v1alpha1.AgentSession
		if err := f.c.Get(t.Context(), client.ObjectKey{Namespace: f.srv.Policy.SessionNamespace, Name: s.Name}, &sess); err != nil {
			t.Fatal(err)
		}
		pod := modelProofPod(t, f, sess.Namespace, sess.Name, controller.ServiceAccountName, &sess, true)
		p.sessions = append(p.sessions, &sess)
		p.pods = append(p.pods, pod)
		p.tokens = append(p.tokens, l.token(sess.Namespace+"/"+controller.ServiceAccountName, []string{apiv1.TokenAudience}, pod))
	}
	ns, name, _ := strings.Cut(modelgate.ServiceAccount, "/")
	pod := modelProofPod(t, f, ns, "proof-model-gate-"+f.srv.Policy.SessionNamespace, name, nil, false)
	p.ownToken = l.token(modelgate.ServiceAccount, []string{apiv1.TokenAudience}, pod)
	dir := t.TempDir()
	p.tokenFile, p.keyFile = filepath.Join(dir, "operator.token"), filepath.Join(dir, "claude.key")
	if err := os.WriteFile(p.tokenFile, []byte(p.ownToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.keyFile, []byte(proofAPIKey), 0o600); err != nil {
		t.Fatal(err)
	}
	f.srv.Auth = TokenReviewer{Client: f.c}

	up := httptest.NewTLSServer(http.HandlerFunc(p.upstream))
	t.Cleanup(up.Close)
	dest, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	p.transport = modelRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.anthropic.com" ||
			(r.URL.Path != modelgate.MessagesPath && r.URL.Path != modelgate.CountPath) ||
			r.URL.RawQuery != "" || r.Method != http.MethodPost {
			t.Error("gate constructed an unexpected upstream destination")
			return nil, fmt.Errorf("fake rejected destination")
		}
		req := r.Clone(r.Context())
		req.URL.Scheme, req.URL.Host, req.Host = dest.Scheme, dest.Host, dest.Host
		return up.Client().Transport.RoundTrip(req)
	})
	p.gate = p.startGate(t, f.srv)
	return p
}

func modelProofPod(t *testing.T, f *fixture, ns, name, account string, owner *v1alpha1.AgentSession, confined bool) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.PodSpec{ServiceAccountName: account, Containers: []corev1.Container{{Name: controller.ContainerName, Image: "example.invalid/fixture:v1"}}},
	}
	if owner != nil {
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, v1alpha1.GroupVersion.WithKind("AgentSession"))}
	}
	if confined {
		pod.Labels = map[string]string{v1alpha1.LabelProfile: "duet"}
		pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: protocol.ConfinedEnv, Value: "true"}}
	}
	if err := f.c.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: controller.ContainerName, Image: "example.invalid/fixture:v1", ImageID: "fixture",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
	}}
	if err := f.c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

func (p *modelProof) startGate(t *testing.T, srv *Server) *httptest.Server {
	t.Helper()
	operator := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(operator.Close)
	caFile := filepath.Join(t.TempDir(), "operator.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: operator.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := modelgate.New(modelgate.Config{
		EnabledFile: srv.ModelGate.EnabledFile, WorkspaceID: proofWorkspace, APIKeyFile: p.keyFile,
		OperatorURL: operator.URL, OperatorCAFile: caFile, OperatorTokenFile: p.tokenFile, UpstreamTransport: p.transport,
	}, &p.audit)
	if err != nil {
		t.Fatal(err)
	}
	gate := httptest.NewTLSServer(handler)
	t.Cleanup(gate.Close)
	return gate
}

const (
	goodModelBody       = `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"fixture"}],"max_tokens":32,"stream":true}`
	fixtureStreamStart  = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":0}}}\n\n"
	fixtureStreamFinish = "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
)

func (p *modelProof) upstream(w http.ResponseWriter, r *http.Request) {
	p.upCalls.Add(1)
	if r.Header.Get("X-Api-Key") != proofAPIKey || r.Header.Get("Anthropic-Version") != "2023-06-01" {
		p.f.t.Error("fake upstream did not receive the gate-owned request headers")
	}
	for _, name := range []string{"Authorization", "Proxy-Authorization", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Anthropic-Api-Key", "Cookie", "X-Claude-Code-Session-Id", "X-Arbitrary", "Anthropic-Workspace-Id"} {
		if r.Header.Get(name) != "" {
			p.f.t.Errorf("caller header %s reached the fake provider", name)
		}
	}
	body, _ := io.ReadAll(r.Body)
	if bytes.Contains(body, []byte(`"metadata"`)) {
		p.f.t.Error("caller-provided model attribution reached the provider")
	}
	w.Header().Set("Anthropic-Workspace-Id", proofWorkspace)
	w.Header().Set("X-Api-Key", proofAPIKey)
	w.Header().Set("Set-Cookie", proofAPIKey)
	if bytes.Contains(body, []byte("redirect-fixture")) {
		w.Header().Set("Location", "https://example.invalid/redirect")
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}
	if bytes.Contains(body, []byte("workspace-fixture")) {
		w.Header().Set("Anthropic-Workspace-Id", "wrkspc_wrong_fixture")
	}
	if bytes.Contains(body, []byte("error-fixture")) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		// Include escaped key text and both projected tokens. The gate
		// scrubs structured values after decoding.
		escapedKey := strings.Replace(proofAPIKey, "s", `\u0073`, 1)
		_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":"fixture %s %s %s"}}`, escapedKey, p.tokens[0], p.ownToken)
		return
	}
	if r.URL.Path == modelgate.CountPath {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":12}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, fixtureStreamStart)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	if bytes.Contains(body, []byte("hold-fixture")) {
		<-r.Context().Done()
		p.ended <- struct{}{}
		return
	}
	if bytes.Contains(body, []byte("broken-fixture")) {
		return
	}
	_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"synthetic-answer %s\"}}\n\n", proofAPIKey)
	_, _ = io.WriteString(w, fixtureStreamFinish)
}

func modelProofRequest(ctx context.Context, gate *httptest.Server, method, path, token, body string, headers http.Header) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, gate.URL+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for key, values := range headers {
		for _, value := range values {
			r.Header.Add(key, value)
		}
	}
	return gate.Client().Do(r)
}

func (p *modelProof) want(t *testing.T, method, path, token, body string, headers http.Header, status int) string {
	t.Helper()
	res, err := modelProofRequest(t.Context(), p.gate, method, path, token, body, headers)
	if err != nil {
		t.Fatal("model gate request failed")
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != status {
		t.Fatalf("model gate status=%d want=%d, read error=%t", res.StatusCode, status, err != nil)
	}
	for _, secret := range append([]string{proofAPIKey, p.ownToken}, p.tokens...) {
		if strings.Contains(string(raw), secret) || strings.Contains(p.audit.String(), secret) {
			t.Fatal("credential reached a response or the audit log")
		}
	}
	if res.Header.Get("X-Api-Key") != "" || res.Header.Get("Set-Cookie") != "" || res.Header.Get("Location") != "" {
		t.Fatal("provider credential or redirect header reached a client")
	}
	return string(raw)
}

func TestModelGateEnvtestIdentityAndStream(t *testing.T) {
	p := newModelProof(t)
	f := p.f
	k8s, err := kubernetes.NewForConfig(envConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	l := &live{t: t, cs: k8s}
	sa := f.srv.Policy.SessionNamespace + "/" + controller.ServiceAccountName
	ordinary := p.sessions[0].DeepCopy()
	ordinary.ObjectMeta = metav1.ObjectMeta{Name: "ordinary-model-proof", Namespace: f.srv.Policy.SessionNamespace}
	ordinary.Spec.Confined, ordinary.Spec.Parent, ordinary.Spec.Model = false, humanSA, "claude-opus-5-5"
	if err := f.c.Create(t.Context(), ordinary); err != nil {
		t.Fatal(err)
	}
	ordinaryPod := modelProofPod(t, f, ordinary.Namespace, ordinary.Name, controller.ServiceAccountName, ordinary, false)
	ordinaryToken := l.token(sa, []string{apiv1.TokenAudience}, ordinaryPod)
	foreignNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "model-proof-foreign-"}}
	if err := f.c.Create(t.Context(), foreignNS); err != nil {
		t.Fatal(err)
	}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: foreignNS.Name, Name: controller.ServiceAccountName}}
	if err := f.c.Create(t.Context(), account); err != nil {
		t.Fatal(err)
	}
	foreign := p.sessions[0].DeepCopy()
	foreign.ObjectMeta = metav1.ObjectMeta{Name: foreign.Name, Namespace: foreignNS.Name,
		Labels: foreign.Labels, Annotations: foreign.Annotations}
	if err := f.c.Create(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	foreignPod := modelProofPod(t, f, foreign.Namespace, foreign.Name, account.Name, foreign, true)
	foreignToken := l.token(foreign.Namespace+"/"+account.Name, []string{apiv1.TokenAudience}, foreignPod)
	wrongAudience := l.token(sa, []string{"different-operator"}, p.pods[0])
	for _, tc := range []struct {
		token  string
		status int
	}{
		{"", 401}, {"forged-pod-fixture", 403}, {ordinaryToken, 403}, {foreignToken, 403}, {wrongAudience, 403},
	} {
		p.want(t, http.MethodPost, modelgate.MessagesPath, tc.token, goodModelBody, nil, tc.status)
	}
	if p.upCalls.Load() != 0 {
		t.Fatal("invalid identity reached the upstream")
	}

	headers := http.Header{
		"X-Api-Key": {"caller-api-key"}, "Proxy-Authorization": {"Bearer proxy-fixture"},
		"Forwarded": {"for=example.invalid"}, "X-Forwarded-For": {"198.51.100.2"}, "X-Forwarded-Host": {"other.invalid"},
		"X-Anthropic-Api-Key": {"another-fixture"}, "Cookie": {"key=fixture"}, "X-Arbitrary": {"fixture"},
		"X-Claude-Code-Session-Id": {p.sessions[1].Name}, "Anthropic-Workspace-Id": {"wrkspc_spoof"},
	}
	spoof := strings.Replace(goodModelBody, "{", fmt.Sprintf(`{"metadata":{"user_id":%q},`, p.sessions[1].Name), 1)
	reply := p.want(t, http.MethodPost, modelgate.MessagesPath+"?beta=true", p.tokens[0], spoof, headers, 200)
	if !strings.Contains(reply, "synthetic-answer [redacted]") || !strings.Contains(reply, "message_stop") {
		t.Fatal("gate did not relay the complete scrubbed stream")
	}
	_, ledger, err := f.srv.readModelLedger(t.Context())
	if err != nil || len(ledger.Calls) != 1 || ledger.Calls[0].Session != string(p.sessions[0].UID) || ledger.Calls[0].Ended.IsZero() {
		t.Fatal("model call was not settled under the authenticated pod's session")
	}
	if !strings.Contains(p.audit.String(), p.sessions[0].Name) || strings.Contains(p.audit.String(), p.sessions[1].Name) ||
		strings.Contains(p.audit.String(), "synthetic-answer") {
		t.Fatal("audit carried the caller-selected session or a response fragment")
	}
	p.want(t, http.MethodPost, modelgate.CountPath, p.tokens[0],
		`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"fixture"}]}`, nil, 200)
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[0], strings.Replace(goodModelBody, proofModel, "claude-sonnet-5-6", 1), nil, 403)
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[0],
		strings.Replace(goodModelBody, "{", `{"model":"claude-sonnet-5-6",`, 1), nil, 400)
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[0], goodModelBody,
		http.Header{"Authorization": {"Bearer ambiguous-fixture"}}, 401)
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[0], strings.Replace(goodModelBody, "fixture", "error-fixture", 1), nil, 400)
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[0], strings.Replace(goodModelBody, "fixture", "redirect-fixture", 1), nil, 502)
	for _, path := range []string{"/v1/models", "/v1/%6dessages", "/v1%2fmessages", "/v1//messages", "/v1/messages/", "/v1/messages?target=value"} {
		p.want(t, http.MethodPost, path, p.tokens[0], goodModelBody, nil, 404)
	}
	p.want(t, http.MethodGet, modelgate.MessagesPath, p.tokens[0], "", nil, 405)

	// The worker cannot use the ledger route even with its genuine pod token.
	op := httptest.NewTLSServer(f.srv.Handler())
	defer op.Close()
	check := &live{t: t, base: op.URL, http: op.Client()}
	check.want(http.MethodPost, modelgate.OperatorPath, p.tokens[0], modelgate.OperatorRequest{Operation: modelgate.OpTrip}, 403)
	check.want(http.MethodGet, apiv1.SessionsPath, p.ownToken, nil, 403)

	// A signed token minted for a hold, a stopped session, an expired
	// session, or a deleted pod cannot authorize a model call.
	p.pods[1].Labels[v1alpha1.LabelHold] = "true"
	f.mustUpdate(p.pods[1])
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[1], goodModelBody, nil, 403)
	delete(p.pods[1].Labels, v1alpha1.LabelHold)
	f.mustUpdate(p.pods[1])
	p.sessions[1].Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	f.mustUpdate(p.sessions[1])
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[1], goodModelBody, nil, 403)
	p.clock.Add(int64((4 * time.Hour) / time.Second))
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[0], goodModelBody, nil, 403)
	p.clock.Add(-int64((4 * time.Hour) / time.Second))
	if err := f.c.Delete(t.Context(), p.pods[0], client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[0], goodModelBody, nil, 403)
}

func TestModelGateEnvtestStopSwitchAndWorkspace(t *testing.T) {
	p := newModelProof(t)
	f := p.f
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	res, err := modelProofRequest(ctx, p.gate, http.MethodPost, modelgate.MessagesPath, p.tokens[0],
		strings.Replace(goodModelBody, "fixture", "hold-fixture", 1), nil)
	if err != nil || res.StatusCode != 200 {
		t.Fatal("could not open the held stream")
	}
	defer func() { _ = res.Body.Close() }()
	p.sessions[0].Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	f.mustUpdate(p.sessions[0])
	select {
	case <-p.ended:
	case <-ctx.Done():
		t.Fatal("live stream did not end within 15 seconds of the session stop")
	}
	body, _ := io.ReadAll(res.Body)
	if strings.Contains(string(body), "message_stop") {
		t.Fatal("gate returned a completed response for a stopped stream")
	}

	switchCtx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	stream, err := modelProofRequest(switchCtx, p.gate, http.MethodPost, modelgate.MessagesPath, p.tokens[1],
		strings.Replace(goodModelBody, "fixture", "hold-fixture", 1), nil)
	if err != nil || stream.StatusCode != 200 {
		t.Fatal("could not open the stream used to prove the switch")
	}
	defer func() { _ = stream.Body.Close() }()
	switchFile := f.srv.ModelGate.EnabledFile
	if err := os.Rename(switchFile, switchFile+".saved"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.ended:
	case <-switchCtx.Done():
		t.Fatal("live stream did not end within 15 seconds of removing the switch")
	}
	_, _ = io.Copy(io.Discard, stream.Body)
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[1], goodModelBody, nil, 503)
	if err := os.Mkdir(switchFile, 0o700); err != nil {
		t.Fatal(err)
	}
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[1], goodModelBody, nil, 503)
	if err := os.Remove(switchFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(switchFile, []byte("false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[1], goodModelBody, nil, 503)
	if err := os.WriteFile(switchFile, []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[1], strings.Replace(goodModelBody, "fixture", "workspace-fixture", 1), nil, 502)
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[1], goodModelBody, nil, 503)
	restarted := secondDuetReplica(f)
	p.gate = p.startGate(t, restarted.srv)
	p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[1], goodModelBody, nil, 503)
}

func TestModelGateEnvtestBudgetsRaceAndSurviveRestart(t *testing.T) {
	for _, which := range []string{"daily", "weekly"} {
		t.Run(which, func(t *testing.T) {
			p := newModelProof(t)
			cost, _, _ := modelgate.WorstCase(proofModel, 32, false)
			if which == "daily" {
				p.f.srv.ModelGate.Daily = cost
			} else {
				p.f.srv.ModelGate.Weekly = cost
			}
			// Recreate the handlers with matching production-style limits.
			first := p.startGate(t, p.f.srv)
			second := p.startGate(t, secondDuetReplica(p.f).srv)
			start := make(chan struct{})
			statuses := make(chan int, 2)
			for i, gate := range []*httptest.Server{first, second} {
				go func() {
					<-start
					body := strings.Replace(goodModelBody, "fixture", "broken-fixture", 1)
					res, err := modelProofRequest(t.Context(), gate, http.MethodPost, modelgate.MessagesPath, p.tokens[i], body, nil)
					if err != nil {
						statuses <- 0
						return
					}
					_, _ = io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
					statuses <- res.StatusCode
				}()
			}
			close(start)
			a, b := <-statuses, <-statuses
			if min(a, b) != http.StatusOK || max(a, b) != http.StatusTooManyRequests || p.upCalls.Load() != 1 {
				t.Fatalf("last-budget race yielded HTTP %d and %d with %d upstream calls", a, b, p.upCalls.Load())
			}
			_, entry, err := p.f.srv.readModelLedger(t.Context())
			if err != nil || *entry.Spend.Daily != cost || *entry.Spend.Weekly != cost || len(entry.Calls) != 1 || entry.Calls[0].Ended.IsZero() {
				t.Fatal("the broken stream did not keep its whole reservation")
			}
			p.gate = p.startGate(t, secondDuetReplica(p.f).srv)
			p.want(t, http.MethodPost, modelgate.MessagesPath, p.tokens[0], goodModelBody, nil, 429)
		})
	}
}
