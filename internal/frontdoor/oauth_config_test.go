package frontdoor

import (
	"strings"
	"testing"
	"time"
)

func TestDuetOAuthConfigRequiresExactPins(t *testing.T) {
	p := newDuetProof(t)
	for key, mutate := range map[string]func(*OAuthConfig){
		"resource":        func(c *OAuthConfig) { c.ResourceURL = "" },
		"resource scheme": func(c *OAuthConfig) { c.ResourceURL = "http://example.test/mcp" },
		"resource slash":  func(c *OAuthConfig) { c.ResourceURL += "/" },
		"resource query":  func(c *OAuthConfig) { c.ResourceURL += "?" },
		"resource hash":   func(c *OAuthConfig) { c.ResourceURL += "#fragment" },
		"resource user":   func(c *OAuthConfig) { c.ResourceURL = "https://user@example.test/mcp" },
		"resource port":   func(c *OAuthConfig) { c.ResourceURL = "https://example.test:65536/mcp" },
		"issuer":          func(c *OAuthConfig) { c.Issuer = "" },
		"issuer query":    func(c *OAuthConfig) { c.Issuer += "?a=b" },
		"issuer hash":     func(c *OAuthConfig) { c.Issuer += "#" },
		"issuer user":     func(c *OAuthConfig) { c.Issuer = "https://user@example.test/issuer/" },
		"client":          func(c *OAuthConfig) { c.ClientID = "" },
		"client newline":  func(c *OAuthConfig) { c.ClientID += "\n" },
		"scope":           func(c *OAuthConfig) { c.Scope = "openid" },
		"no keys":         func(c *OAuthConfig) { c.JWKSFile = "" },
		"duplicate keys": func(c *OAuthConfig) {
			c.JWKSFile += ".duplicates"
			writeFile(t, c.JWKSFile, p.issuer.jwks(t, p.issuer.jwk(), p.issuer.jwk()))
		},
		"subject":         func(c *OAuthConfig) { c.SubjectSHA256 = "invalid" },
		"ranges":          func(c *OAuthConfig) { c.ClientRanges = "" },
		"bad ranges":      func(c *OAuthConfig) { c.ClientRanges = "192.0.2.1/24,198.51.100.0/24" },
		"catch-all range": func(c *OAuthConfig) { c.ClientRanges = "0.0.0.0/0" },
	} {
		cfg := p.cfg.OAuth
		mutate(&cfg)
		if _, err := newOAuthVerifier(cfg); err == nil {
			t.Errorf("%s: invalid OAuth configuration accepted", key)
		}
	}
	verifier, err := newOAuthVerifier(p.cfg.OAuth)
	if err != nil || !strings.HasSuffix(verifier.cfg.Issuer, "/issuer/") {
		t.Fatal("valid issuer with an exact trailing slash was rejected or normalized")
	}
}

func TestDuetSlidingWriteLimitReleasesOneSlotAtATime(t *testing.T) {
	now := time.Now()
	var limit writeLimit
	for n := 0; n < writeBudget; n++ {
		if retry := limit.take(now.Add(time.Duration(n) * time.Second)); !retry.IsZero() {
			t.Fatal("write budget exhausted too soon")
		}
	}
	first := now.Add(writeWindow)
	if retry := limit.take(first.Add(-time.Nanosecond)); !retry.Equal(first) {
		t.Fatal("wrong first retry")
	}
	if retry := limit.take(first); !retry.IsZero() {
		t.Fatal("write was refused at the first retry time")
	}
	if retry := limit.take(first); !retry.Equal(first.Add(time.Second)) {
		t.Fatal("more than one write was released")
	}
}
