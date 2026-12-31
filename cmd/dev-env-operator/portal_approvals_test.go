package main

import (
	"strings"
	"testing"
)

func TestPortalApprovalsFlags(t *testing.T) {
	const (
		enable = "--enable-portal-approvals"
		asks   = "--enable-asks"
		issuer = "https://issuer.example/application/o/approvals/"
		set    = "--portal-approvals-issuer=" + issuer
	)
	for _, tc := range []struct {
		name string
		args []string
		want string
		fail string
	}{
		{name: "default off"},
		{name: "asks alone", args: []string{asks}},
		{name: "explicitly off", args: []string{enable + "=false", asks}},
		{name: "valid without home portal", args: []string{enable, set, asks}, want: issuer},
		{name: "valid with home portal", args: []string{enable, set, asks, "--enable-portal-reader"}, want: issuer},
		{name: "enable alone", args: []string{enable, asks}, fail: "must be used together"},
		{name: "issuer alone", args: []string{set, asks}, fail: "must be used together"},
		{name: "issuer with explicit false", args: []string{enable + "=false", set, asks}, fail: "must be used together"},
		{name: "empty issuer alone", args: []string{"--portal-approvals-issuer=", asks}, fail: "must be used together"},
		{name: "pair without asks", args: []string{enable, set}, fail: "requires --enable-asks"},
		{name: "pair in foreign namespace", args: []string{enable, set, asks, "--session-namespace=other"}, fail: "requires --session-namespace=dev-agents"},
		{name: "pair in approval namespace", args: []string{enable, set, asks, "--session-namespace=dev-env-approvals"}, fail: "requires --session-namespace=dev-agents"},
		{name: "pair without API", args: []string{enable, set, asks, "--api-bind-address=0"}, fail: "--enable-asks requires the API"},
		{name: "empty issuer", args: []string{enable, asks, "--portal-approvals-issuer="}, fail: "must be an HTTPS URL"},
		{name: "non-HTTPS", args: []string{enable, asks, "--portal-approvals-issuer=http://issuer.example/"}, fail: "must be an HTTPS URL"},
		{name: "issuer with no host", args: []string{enable, asks, "--portal-approvals-issuer=https:///approvals/"}, fail: "must be an HTTPS URL"},
		{name: "issuer with user information", args: []string{enable, asks, "--portal-approvals-issuer=https://user@issuer.example/"}, fail: "must be an HTTPS URL"},
		{name: "issuer with query", args: []string{enable, asks, "--portal-approvals-issuer=" + issuer + "?"}, fail: "must be an HTTPS URL"},
		{name: "issuer with fragment", args: []string{enable, asks, "--portal-approvals-issuer=" + issuer + "#"}, fail: "must be an HTTPS URL"},
		{name: "issuer with whitespace", args: []string{enable, asks, "--portal-approvals-issuer=" + issuer + " "}, fail: "must be an HTTPS URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := parseFlags(tc.args)
			if tc.fail != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fail) {
					t.Fatalf("got %v, want error containing %q", err, tc.fail)
				}
				return
			}
			if err != nil || o.portalApprovalsIssuer != tc.want {
				t.Fatalf("issuer %q with error %v, want issuer %q", o.portalApprovalsIssuer, err, tc.want)
			}
		})
	}
}

func TestPortalApprovalsFlagCallerOverlapsAndBroker(t *testing.T) {
	const account = "dev-env-approvals/dev-env-v2-approvals"
	for _, tc := range []struct {
		name string
		arg  string
		fail string
	}{
		{"human", "--human-service-account=" + account, "overlaps another caller"},
		{"client", "--client-service-accounts=other/workbench," + account, "overlaps another caller"},
		{"coordinator", `--coordinator-hosts=[{"serviceAccount":"` + account + `","hostID":"host","podName":"pod"}]`, "overlaps another caller"},
		{"grant delegate", "--grant-delegates=" + account, "grant-delegates"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, flags := range [][]string{nil, {"--enable-portal-approvals", "--portal-approvals-issuer=https://issuer.example/approval/", "--enable-asks"}} {
				args := append([]string{tc.arg}, flags...)
				if _, err := parseFlags(args); err == nil || !strings.Contains(err.Error(), tc.fail) {
					t.Fatalf("got %v, want error containing %q", err, tc.fail)
				}
			}
		})
	}
	if _, err := parseBrokerFlags([]string{"--grant-delegates=" + account}); err == nil {
		t.Fatal("broker accepted the approval app as a grant delegate")
	}
}

func TestPortalApprovalsRejectsSharingItsNamespace(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		fail string
	}{
		{name: "operator", args: []string{"--templates-namespace=other", "--policy-namespace=other"}, fail: "cannot run the operator in dev-env-approvals"},
		{name: "human", args: []string{"--human-service-account=dev-env-approvals/human"}, fail: "namespace dev-env-approvals overlaps"},
		{name: "client", args: []string{"--client-service-accounts=elsewhere/workbench,dev-env-approvals/client"}, fail: "namespace dev-env-approvals overlaps"},
		{name: "coordinator", args: []string{`--coordinator-hosts=[{"serviceAccount":"dev-env-approvals/coordinator","hostID":"host","podName":"pod"}]`}, fail: "namespace dev-env-approvals overlaps"},
		{name: "delegate", args: []string{"--grant-delegates=dev-env-approvals/delegate"}, fail: "--grant-delegates may not name an account in the approval app namespace"},
		{name: "policy delegate", args: []string{"--grant-delegates=dev-env-approvals/delegate", "--grant-policy-delegates=dev-env-approvals/delegate"}, fail: "--grant-delegates may not name an account in the approval app namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "operator" {
				t.Setenv("POD_NAMESPACE", "dev-env-approvals")
			}
			if _, err := parseFlags(tc.args); err != nil {
				t.Fatalf("configuration with approvals off failed: %v", err)
			}
			args := append([]string{"--enable-portal-approvals", "--portal-approvals-issuer=https://issuer.example/approval/", "--enable-asks"}, tc.args...)
			if _, err := parseFlags(args); err == nil || !strings.Contains(err.Error(), tc.fail) {
				t.Fatalf("got %v, want error containing %q", err, tc.fail)
			}
		})
	}
}

func TestPhoneNoticesUseOperatorPodNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "operator-own-namespace")
	o, err := parseFlags([]string{
		"--enable-asks", "--enable-portal-approvals", "--portal-approvals-issuer=https://issuer.example/approval/",
		"--templates-namespace=templates-ns", "--policy-namespace=policy-ns",
	})
	if err != nil || o.ownNamespace != "operator-own-namespace" {
		t.Fatalf("phone notice namespace %q, error %v", o.ownNamespace, err)
	}
}
