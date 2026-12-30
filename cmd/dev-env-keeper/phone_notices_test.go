package main

import (
	"strings"
	"testing"
)

func TestPhoneNoticeFlags(t *testing.T) {
	const (
		enable = "--enable-phone-notices"
		link   = "--phone-notice-removal-url="
		valid  = "https://approvals.example/phones"
	)
	for _, tc := range []struct {
		name string
		args []string
		on   bool
		err  string
	}{
		{name: "default off"},
		{name: "explicit off", args: []string{enable + "=false", link + "invalid"}},
		{name: "enabled without Ask notifications", args: []string{enable, link + valid}, on: true},
		{name: "missing link", args: []string{enable}, err: "HTTPS removal URL"},
		{name: "non-HTTPS link", args: []string{enable, link + "http://approvals.example"}, err: "HTTPS removal URL"},
		{name: "no host", args: []string{enable, link + "https:///phones"}, err: "HTTPS removal URL"},
		{name: "credentials in the link", args: []string{enable, link + "https://user@approvals.example/phones"}, err: "HTTPS removal URL"},
		{name: "no election", args: []string{enable, link + valid, "--leader-elect=false"}, err: "leader election"},
		{name: "invalid timezone", args: []string{enable, link + valid, "--notice-timezone=No/SuchZone"}, err: "notice timezone"},
		{name: "non-HTTPS Pushover", args: []string{enable, link + valid, "--pushover-url=http://push.example"}, err: "HTTPS Pushover endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := parseFlags(tc.args)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v, want %s", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			k := o.keeperOptions("test")
			if k.PhoneNotices.Enabled != tc.on || k.AskNotifications.Enabled || (tc.on && k.PhoneNotices.Link != valid) {
				t.Fatal("phone notice settings did not reach the keeper independently")
			}
		})
	}
}
