package main

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestCallerRefusesFlagsFromOtherModeEvenWhenEmpty(t *testing.T) {
	for _, argv := range [][]string{
		{"--oauth-issuer="},
		{"--caller=meatball", "--oauth-jwks-file="},
		{"--caller=claude-duet", "--token-file="},
		{"--caller=claude-duet", "--authority-file="},
	} {
		var stderr bytes.Buffer
		if got := run(argv, io.Discard, &stderr); got != 2 || !strings.Contains(stderr.String(), "flag incompatible with caller") {
			t.Errorf("caller flags %v did not refuse with usage status", argv)
		}
	}
}

func TestDuetAuthorityFlagIsUnavailableToTheBearerMode(t *testing.T) {
	var stderr bytes.Buffer
	if code := run([]string{"--duet-authority-file="}, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "flag incompatible with caller") {
		t.Fatal("the bearer caller accepted the Duet authority flag")
	}
}
