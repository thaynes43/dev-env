// Command dev-env-frontdoor serves the configured caller's MCP tools.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"

	"github.com/thaynes43/dev-env/internal/frontdoor"
	"github.com/thaynes43/dev-env/internal/version"
)

// opapiToken is the tracker credential shape. A startup error never prints one.
var opapiToken = regexp.MustCompile(`opapi-[0-9A-Za-z]{16,}`)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "version" {
		if _, err := fmt.Fprintln(stdout, version.Get().String("dev-env-frontdoor")); err != nil {
			return 1
		}
		return 0
	}
	fs := flag.NewFlagSet("dev-env-frontdoor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfg frontdoor.Config
	var duetModels string
	fs.StringVar(&cfg.Caller, "caller", "meatball", "caller: meatball or claude-duet")
	fs.StringVar(&cfg.Listen, "listen", ":8080", "listen address")
	fs.StringVar(&cfg.BearerFile, "token-file", "", "file holding the one bearer token")
	fs.StringVar(&cfg.OAuth.ResourceURL, "oauth-resource-url", "", "exact HTTPS MCP resource URL")
	fs.StringVar(&cfg.OAuth.Issuer, "oauth-issuer", "", "exact HTTPS OAuth issuer URL")
	fs.StringVar(&cfg.OAuth.ClientID, "oauth-client-id", "", "OAuth client ID")
	fs.StringVar(&cfg.OAuth.Scope, "oauth-scope", "", "required OAuth access scope")
	fs.StringVar(&cfg.OAuth.JWKSFile, "oauth-jwks-file", "", "local JWKS file with public signing keys")
	fs.StringVar(&cfg.OAuth.SubjectSHA256, "oauth-subject-sha256", "", "SHA-256 of the permitted OAuth subject")
	fs.StringVar(&cfg.OAuth.ClientRanges, "oauth-client-ranges", "", "comma-separated address ranges in CIDR notation")
	fs.StringVar(&cfg.EnabledFile, "enabled-file", "", "file containing true to enable the OAuth front door")
	fs.StringVar(&duetModels, "duet-models", frontdoor.DefaultDuetModels, "comma-separated full model IDs for Claude Duet coordinator starts")
	fs.StringVar(&cfg.TrackerFile, "tracker-token-file", "", "file holding the tracker credential")
	fs.StringVar(&cfg.OperatorTokenFile, "operator-token-file", "", "projected ServiceAccount token for the operator")
	fs.StringVar(&cfg.APIURL, "api-url", "", "operator API URL")
	fs.StringVar(&cfg.CAFile, "ca-file", "", "PEM CA for the operator API")
	fs.StringVar(&cfg.Opwork, "opwork", "", "opwork executable")
	fs.StringVar(&cfg.Project, "project", "", "OpenProject project")
	fs.StringVar(&cfg.AuthorityFile, "authority-file", "", "optional standing-authority text, re-read on each standing_authority call")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(fs.Args()) != 0 {
		_, _ = fmt.Fprintln(stderr, "dev-env-frontdoor takes no arguments")
		return 2
	}
	if cfg.Caller != "meatball" && cfg.Caller != "claude-duet" {
		_, _ = fmt.Fprintln(stderr, "dev-env-frontdoor: unknown front-door caller")
		return 2
	}
	var disallowed bool
	fs.Visit(func(f *flag.Flag) {
		switch cfg.Caller {
		case "meatball":
			disallowed = disallowed || strings.HasPrefix(f.Name, "oauth-") || f.Name == "enabled-file" || f.Name == "duet-models"
		case "claude-duet":
			disallowed = disallowed || f.Name == "token-file" || f.Name == "authority-file"
		}
	})
	if disallowed {
		_, _ = fmt.Fprintln(stderr, "dev-env-frontdoor: flag incompatible with caller")
		return 2
	}
	if cfg.Caller == "claude-duet" {
		cfg.DuetModels = strings.Split(duetModels, ",")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := frontdoor.Serve(ctx, cfg, stderr); err != nil {
		_, _ = fmt.Fprintln(stderr, "dev-env-frontdoor:", opapiToken.ReplaceAllString(err.Error(), "[redacted]"))
		return 1
	}
	return 0
}
