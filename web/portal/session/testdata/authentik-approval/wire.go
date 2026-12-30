// The disposable stack's TCP relays and write-counting operator.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const wireFiles = "/walk/wire/"

func main() {
	if len(os.Args) != 2 {
		os.Exit(1)
	}
	var err error
	switch os.Args[1] {
	case "replica":
		err = replica()
	case "gateways":
		err = gateways()
	case "isolated":
		err = isolated()
	default:
		err = errors.New("unexpected fixture command")
	}
	if err != nil {
		// Process output can include private configuration or request data.
		fmt.Fprintln(os.Stderr, "disposable wire process stopped")
		os.Exit(1)
	}
}

func replica() error {
	for _, link := range [][2]string{
		{"0.0.0.0:9440", "127.0.0.1:9443"},
		{"127.0.0.1:9444", "wire:9444"},
		{"127.0.0.1:9445", "wire:9445"},
		{"127.0.0.1:5432", "approval-db:5432"},
	} {
		listener, err := net.Listen("tcp4", link[0])
		if err != nil {
			return err
		}
		defer func() { _ = listener.Close() }()
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go relayTCP(conn, link[1])
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	cmd := exec.CommandContext(ctx, "/walk/bin/dev-env-portal", "approval-private")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 8 * time.Second
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func relayTCP(conn net.Conn, target string) {
	defer func() { _ = conn.Close() }()
	upstream, err := net.DialTimeout("tcp4", target, 1500*time.Millisecond)
	if err != nil {
		return
	}
	defer func() { _ = upstream.Close() }()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(upstream, conn)
		_ = upstream.(*net.TCPConn).CloseWrite()
		close(done)
	}()
	_, _ = io.Copy(conn, upstream)
	_ = conn.Close()
	<-done
}

// The stack has only an internal bridge. Check for an absent default route,
// plus failed external DNS and TCP, before exercising the real DNS names.
func isolated() error {
	routes, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(routes), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && fields[1] == "00000000" {
			return errors.New("fixture has a default route")
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			return err
		}
		for _, address := range addresses {
			ip, _, err := net.ParseCIDR(address.String())
			if err != nil || (ip.To4() == nil && !ip.IsLinkLocalUnicast()) {
				return errors.New("fixture has unexpected external IPv6 connectivity")
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if addrs, err := net.DefaultResolver.LookupHost(ctx, "example.org"); err == nil || len(addrs) != 0 {
		return errors.New("fixture resolved a public DNS name")
	}
	if conn, err := net.DialTimeout("tcp4", "1.1.1.1:443", time.Second); err == nil {
		_ = conn.Close()
		return errors.New("fixture reached a public address")
	}
	return nil
}

func approvalRelay(public bool) (http.Handler, func(http.ResponseWriter, *http.Request) bool, error) {
	cert, err := os.ReadFile(wireFiles + "app.crt")
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(cert) {
		return nil, nil, errors.New("missing disposable app certificate")
	}
	host, port := "app.approval.test", "9440"
	if public {
		host, port = "approve.haynesnetwork.com", "8443"
	}
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12},
		ResponseHeaderTimeout: 25 * time.Second,
	}
	var selected atomic.Uint32
	targets := []string{"replica-a", "replica-b"}
	var relays []*httputil.ReverseProxy
	for _, name := range targets {
		proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "https", Host: net.JoinHostPort(name, port)})
		proxy.Transport = transport
		proxy.ErrorLog = log.New(io.Discard, "", 0)
		proxy.ModifyResponse = func(response *http.Response) error {
			response.Header.Set("X-Proof-Replica", name)
			return nil
		}
		relays = append(relays, proxy)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relays[selected.Load()].ServeHTTP(w, r)
	})
	control := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			for i, name := range targets {
				if r.URL.Path == "/select/"+name {
					selected.Store(uint32(i))
					w.WriteHeader(http.StatusNoContent)
					return true
				}
			}
		}
		return false
	}
	return handler, control, nil
}

func gateways() error {
	target := &url.URL{Scheme: "http", Host: "server:9000"}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	proxy.Transport = &http.Transport{
		DialContext:           (&net.Dialer{Timeout: time.Second}).DialContext,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	var authTime struct {
		sync.Mutex
		sample int
		unix   int64
	}
	proxy.ModifyResponse = func(response *http.Response) error {
		if response.Request.URL.Path != "/application/o/token/" || response.StatusCode != http.StatusOK {
			return nil
		}
		unix, present, err := observeAuthTime(response)
		if present {
			authTime.Lock()
			authTime.sample++
			authTime.unix = unix
			authTime.Unlock()
		}
		return err
	}
	identity := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/proof/") {
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, "Disposable proof callback")
			return
		}
		r.Header.Set("X-Forwarded-Proto", "https")
		if r.URL.Path == "/application/o/token/" {
			r.Header.Set("Accept-Encoding", "identity")
		}
		proxy.ServeHTTP(w, r)
	})
	token, err := os.ReadFile(wireFiles + "operator-token")
	if err != nil {
		return err
	}
	operator := newOperator(strings.TrimSpace(string(token)))
	public := os.Getenv("WALK_MODE") == "public"
	app, selectReplica, err := approvalRelay(public)
	if err != nil {
		return err
	}
	fail := make(chan error, 4)
	if public {
		// The two public browser names resolve to the same disposable ingress.
		var certs []tls.Certificate
		for _, name := range []string{"app", "identity"} {
			cert, err := tls.LoadX509KeyPair(wireFiles+name+".crt", wireFiles+name+".key")
			if err != nil {
				return err
			}
			certs = append(certs, cert)
		}
		browserTLS := &http.Server{
			Addr: ":443", TLSConfig: &tls.Config{Certificates: certs, MinVersion: tls.VersionTLS12},
			ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0),
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Host {
				case "approve.haynesnetwork.com":
					app.ServeHTTP(w, r)
				case "authentik.haynesnetwork.com":
					identity.ServeHTTP(w, r)
				default:
					http.NotFound(w, r)
				}
			}),
		}
		go func() { fail <- browserTLS.ListenAndServeTLS("", "") }()
		go serve(fail, ":8443", http.HandlerFunc(operator.request), "operator")
	} else {
		go serve(fail, ":9443", app, "app")
		go serve(fail, ":9444", identity, "identity")
		go serve(fail, ":9445", http.HandlerFunc(operator.request), "operator")
	}
	go serve(fail, ":9446", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if selectReplica(w, r) {
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/auth-time" {
			authTime.Lock()
			defer authTime.Unlock()
			reply(w, map[string]any{"sample": authTime.sample, "unix": authTime.unix})
			return
		}
		operator.control(w, r)
	}), "")
	return <-fail
}

// The disposable relay exposes only the authentication timestamp for evidence.
// The actual response goes to the portal, which verifies the signed claims.
func observeAuthTime(response *http.Response) (int64, bool, error) {
	const limit = 128 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	_ = response.Body.Close()
	if err != nil || len(body) > limit {
		return 0, false, errors.New("invalid fixture token response size")
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	var token struct {
		ID string `json:"id_token"`
	}
	if json.Unmarshal(body, &token) != nil || token.ID == "" {
		return 0, false, nil
	}
	parts := strings.Split(token.ID, ".")
	if len(parts) != 3 {
		return 0, true, nil
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	var data struct {
		AuthTime int64 `json:"auth_time"`
	}
	if err != nil || json.Unmarshal(claims, &data) != nil {
		return 0, true, nil
	}
	return data.AuthTime, true, nil
}

func serve(fail chan<- error, addr string, handler http.Handler, key string) {
	server := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	if key == "" {
		fail <- server.ListenAndServe()
		return
	}
	fail <- server.ListenAndServeTLS(wireFiles+key+".crt", wireFiles+key+".key")
}

type fakeOperator struct {
	mu      sync.Mutex
	token   string
	asks    map[string]apiv1.Ask
	labels  map[string]string
	writes  map[string]int
	reads   int
	notices map[string]bool
}

func newOperator(token string) *fakeOperator {
	o := &fakeOperator{token: token, asks: map[string]apiv1.Ask{}, labels: map[string]string{}, writes: map[string]int{}, notices: map[string]bool{}}
	now := time.Now().UTC()
	for i, label := range []string{"first", "approve", "deny", "other", "changed", "stale", "borrowed", "restricted", "remove", "outage", "expiry", "admin"} {
		id := fmt.Sprintf("ask-%016x", i+1)
		o.labels[label] = id
		o.asks[id] = apiv1.Ask{
			ID: id, Type: apiv1.AskTypeApproval, State: apiv1.AskStateOpen,
			Question:  "May the sample agent run the " + label + " check?",
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
			Context: apiv1.AskContext{SessionName: "sample-agent", SessionUID: "00000000-1111-2222-3333-444444444444", WorkPackage: 424242},
			Scope:   &apiv1.AskScope{Action: "Run one read-only check", Target: "Made-up sample files", ExpiresAt: now.Add(time.Hour)},
		}
	}
	return o
}

func (o *fakeOperator) request(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+o.token {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if r.Method == http.MethodPost && r.URL.Path == apiv1.PortalPhoneAddedPath {
		var input apiv1.PhoneAddedRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF ||
			!apiv1.ValidPhoneNoticeID(input.ID) || o.notices[input.ID] {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		addedAt, err := time.Parse(time.RFC3339Nano, input.AddedAt)
		if err != nil || time.Since(addedAt) > time.Minute || time.Until(addedAt) > time.Minute {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		o.notices[input.ID] = true
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method == http.MethodGet {
		o.reads++
	}
	if r.Method == http.MethodGet && r.URL.Path == apiv1.PortalAsksPath {
		list := apiv1.AskList{Asks: []apiv1.Ask{}, Complete: true}
		for _, ask := range o.asks {
			if ask.EffectiveState(time.Now()) == apiv1.AskStateOpen {
				list.Asks = append(list.Asks, ask)
			}
		}
		slices.SortFunc(list.Asks, func(a, b apiv1.Ask) int { return strings.Compare(a.ID, b.ID) })
		reply(w, list)
		return
	}
	raw, ok := strings.CutPrefix(r.URL.Path, apiv1.PortalAsksPath+"/")
	id, answer := strings.CutSuffix(raw, apiv1.AskAnswerSuffix)
	ask, found := o.asks[id]
	switch {
	case !ok || !found:
		http.NotFound(w, r)
	case r.Method == http.MethodGet && !answer:
		reply(w, ask)
	case r.Method == http.MethodPost && answer:
		// Count every attempt, even if the fake operator would refuse it.
		o.writes[id]++
		var input apiv1.AskAnswerRequest
		now := time.Now().UTC()
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&input) != nil ||
			input.ValidateForAt(ask, now) != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		ask.State = apiv1.AskStateAnswered
		ask.Answer = &apiv1.AskAnswer{Approved: input.Approved, AnsweredAt: now, AnsweredBy: input.Actor}
		o.asks[id] = ask
		reply(w, ask)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (o *fakeOperator) control(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/cases":
		cases := map[string]apiv1.Ask{}
		for label, id := range o.labels {
			cases[label] = o.asks[id]
		}
		reply(w, cases)
	case r.Method == http.MethodGet && r.URL.Path == "/counts":
		writes := map[string]int{}
		for label, id := range o.labels {
			writes[label] = o.writes[id]
		}
		reply(w, map[string]any{"writes": writes, "reads": o.reads, "notices": len(o.notices)})
	case r.Method == http.MethodPost && r.URL.Path == "/change":
		id := o.labels["changed"]
		o.asks[id].Scope.Target = "Different made-up sample files"
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func reply(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
