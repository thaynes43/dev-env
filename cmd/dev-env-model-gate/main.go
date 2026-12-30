// Command dev-env-model-gate proxies the Claude Messages API for Duet.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/modelgate"
	"github.com/thaynes43/dev-env/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const streamDrain = 3 * time.Minute

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "version" {
		if _, err := fmt.Fprintln(stdout, version.Get().String("dev-env-model-gate")); err != nil {
			return 1
		}
		return 0
	}
	flags := flag.NewFlagSet("dev-env-model-gate", flag.ContinueOnError)
	// Flag parser errors can echo their inputs. Credentials are accepted
	// only from projected files, and diagnostics never print argument values.
	flags.SetOutput(io.Discard)
	var cfg modelgate.Config
	addr := flags.String("listen", ":8443", "HTTPS listen address")
	cert := flags.String("tls-cert-file", "", "PEM certificate file")
	key := flags.String("tls-key-file", "", "PEM TLS private key file")
	flags.StringVar(&cfg.EnabledFile, "enabled-file", "", "shared Duet front-door enable file")
	flags.StringVar(&cfg.APIKeyFile, "api-key-file", "", "Claude Console workspace API key file")
	flags.StringVar(&cfg.WorkspaceID, "workspace-id", "", "expected Claude API workspace ID")
	flags.StringVar(&cfg.OperatorURL, "operator-url", "", "operator HTTPS base URL")
	flags.StringVar(&cfg.OperatorCAFile, "operator-ca-file", "", "PEM CA for the operator")
	flags.StringVar(&cfg.OperatorTokenFile, "operator-token-file", "", "gate ServiceAccount token for the operator audience")
	if err := flags.Parse(args); err != nil || len(flags.Args()) != 0 || *cert == "" || *key == "" {
		flags.SetOutput(stderr)
		flags.PrintDefaults()
		return 2
	}
	handler, err := modelgate.New(cfg, stdout)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	_, err = tls.LoadX509KeyPair(*cert, *key)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "model gate TLS certificate is unavailable")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv := &http.Server{
		Addr: *addr, Handler: handler, ErrorLog: log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return requests },
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				pair, err := tls.LoadX509KeyPair(*cert, *key)
				return &pair, err
			},
		},
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: modelgate.ReadTimeout,
		WriteTimeout: modelgate.CallTimeout + modelgate.WriteTimeout, IdleTimeout: 45 * time.Second,
		MaxHeaderBytes: 32 << 10, DisableGeneralOptionsHandler: true,
	}
	finished := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		select {
		case <-ctx.Done():
			handler.Shutdown(srv, cancelRequests, streamDrain)
		case <-finished:
			handler.Shutdown(srv, cancelRequests, 0)
		}
	}()
	err = srv.ListenAndServeTLS("", "")
	close(finished)
	<-drained
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		_, _ = fmt.Fprintln(stderr, "model gate HTTPS listener failed")
		return 1
	}
	return 0
}
