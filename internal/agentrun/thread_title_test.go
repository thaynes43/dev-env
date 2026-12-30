package agentrun

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestThreadStartTitleLegacyClientAndOperator(t *testing.T) {
	// The strict request shape from before OP1502.
	type oldThreadRequest struct {
		Coordinator         bool
		Model, Effort, Name string
		Repo, Wait, Handoff string
	}
	out := hostResult(t, apiv1.ThreadResponded, "")
	for _, explicit := range []bool{false, true} {
		h, c := threadAPIHarness(t, func(w http.ResponseWriter, _ *http.Request, body []byte) {
			d := json.NewDecoder(bytes.NewReader(body))
			d.DisallowUnknownFields()
			var old oldThreadRequest
			if err := d.Decode(&old); err != nil {
				apiError(w, http.StatusBadRequest, apiv1.CodeInvalid, "the body is not a valid request: "+err.Error())
				return
			}
			_, _ = w.Write(out)
		})
		args := codexThreadArgs(h)
		if explicit {
			h.mustRun(ExitFailed, append(args, "--title", "  Café task  ")...)
			if r := threadResult(t, h); r.Error == nil || r.Error.Code != "route_unsupported" || !strings.Contains(r.Error.Message, "operator does not accept --title") {
				t.Fatalf("old operator refusal %+v", r.Error)
			}
			request := h.api.requests()[0]
			body := apiv1.ThreadStartRequest{}
			if err := json.Unmarshal(request.body, &body); err != nil || body.Title == nil || *body.Title != "Café task" {
				t.Fatalf("explicit title missing or untrimmed: %v", err)
			}
		} else {
			h.mustRun(ExitOK, args...)
			if bytes.Contains(h.api.requests()[0].body, []byte(`"title"`)) {
				t.Fatal("unset title sent on the wire")
			}
		}
		if c.calls != 0 || len(h.api.requests()) != 1 {
			t.Fatal("old operator caused retry or route fallback")
		}
	}
}

func TestThreadStartTitleDirectAndOldAgentd(t *testing.T) {
	view := runningOn(codexHostView(""), "test-node")
	for _, title := range []string{"Task title ä", strings.Repeat("界", 80)} {
		h, c := threadHarness(t, view, ExitOK, hostResult(t, apiv1.ThreadResponded, ""))
		h.mustRun(ExitOK, codexThreadArgs(h, "--title", "  "+title+"  ")...)
		i := slices.Index(c.argv, "--title")
		if i < 0 || i+1 >= len(c.argv) || c.argv[i+1] != title || c.calls != 1 || c.stdin != threadHandoff {
			t.Fatalf("exec %q, calls %d", c.argv, c.calls)
		}
	}
	h, c := threadHarness(t, view, ExitUsage, nil)
	c.stderr = "agentd: usage: ctl thread-start --model M --effort E"
	h.mustRun(ExitFailed, codexThreadArgs(h, "--title", "Example")...)
	if result := threadResult(t, h); result.Error == nil || result.Error.Code != "route_unsupported" || c.calls != 1 {
		t.Fatalf("old agentd result %+v, calls %d", result, c.calls)
	}
}

func TestThreadStartTitleValidationBeforeTransport(t *testing.T) {
	for _, title := range []string{"", " ", strings.Repeat("ä", 81), "line\nbreak", "control\x01", "😃"} {
		h, c := threadAPIHarness(t, func(http.ResponseWriter, *http.Request, []byte) {
			t.Error("invalid title reached the operator")
		})
		h.mustRun(ExitUsage, codexThreadArgs(h, "--title", title)...)
		if r := threadResult(t, h); r.Error == nil || r.Error.Code != "invalid_input" || c.calls != 0 {
			t.Fatalf("invalid title %q: %+v, execs %d", title, r.Error, c.calls)
		}
	}
}

func TestThreadTitleCLIRoutes(t *testing.T) {
	const title = "Native title"
	want := apiv1.ThreadTitleResult{Host: threadHostName, ThreadID: statusThread, Title: title}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"direct", "session API", "coordinator API", "old agentd", "old operator"} {
		t.Run(route, func(t *testing.T) {
			args := []string{"thread", "title", threadHostName, statusThread, "--title", " " + title}
			if route == "coordinator API" {
				args = append(args, "--coordinator")
			}
			var h *harness
			var c *capture
			exit := ExitOK
			if route == "direct" || route == "old agentd" {
				view := runningOn(codexHostView(""), "test-node")
				view.UID = "synthetic-uid"
				h, c = threadHarness(t, view, ExitOK, raw)
				if route == "old agentd" {
					exit = ExitFailed
					h, c = threadHarness(t, view, ExitUsage, nil)
					c.stderr = "agentd: usage: ctl status | rescue"
				}
				h.vars[envAgentdTokenFile] = h.write("pod-token", "x")
				h.vars[envWorkbench] = "1"
			} else {
				h, c = threadAPIHarness(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
					if r.Method != http.MethodPut || r.URL.Path != apiv1.SessionThreadTitlePath(threadHostName, statusThread) {
						t.Errorf("wrong title route %s %s", r.Method, r.URL.Path)
					}
					var req apiv1.ThreadTitleRequest
					if err := json.Unmarshal(body, &req); err != nil || req.Title != title || req.Coordinator != (route == "coordinator API") {
						t.Errorf("wrong title request %+v %v", req, err)
					}
					if route == "old operator" {
						apiError(w, http.StatusNotFound, apiv1.CodeNotFound, "no route "+r.Method+" "+r.URL.Path)
						return
					}
					_, _ = w.Write(raw)
				})
				if route == "old operator" {
					exit = ExitFailed
				}
			}
			h.mustRun(exit, args...)
			expected := want
			if exit == ExitFailed {
				expected.Title, expected.Code = "", "route_unsupported"
			}
			var got apiv1.ThreadTitleResult
			if json.Unmarshal(h.stdout.Bytes(), &got) != nil || got != expected {
				t.Fatalf("receipt %q, want %+v", h.stdout.String(), expected)
			}
			if route == "direct" || route == "old agentd" {
				i := slices.Index(c.argv, "--")
				wantArgv := []string{"--", "agentd", "ctl", "thread-title", "--host", threadHostName, "--thread", statusThread, "--title", title, "--expected-session-uid", "synthetic-uid"}
				if i < 0 || !slices.Equal(c.argv[i:], wantArgv) || c.calls != 1 || c.stdin != "" || slices.Contains(c.argv, "-i") {
					t.Fatalf("wrong metadata exec %q, calls %d, stdin %q", c.argv, c.calls, c.stdin)
				}
			} else if c.calls != 0 || len(h.api.requests()) != 1 {
				t.Fatalf("execs %d, requests %d", c.calls, len(h.api.requests()))
			}
		})
	}
}

func TestThreadStatusTitleAndOldAgentd(t *testing.T) {
	const title = "Provider title A"
	without := hostResult(t, apiv1.ThreadResponded, "")
	with := bytes.Replace(without, []byte(`"version":`), []byte(`"title":"`+title+`","version":`), 1)
	h, _ := threadHarness(t, runningOn(codexHostView(""), "test-node"), ExitOK, with)
	h.mustRun(ExitOK, statusArgs()...)
	if result := threadResult(t, h); result.Title != title {
		t.Fatalf("lost provider title: %+v", result)
	}

	h, c := threadHarness(t, runningOn(codexHostView(""), "test-node"), ExitOK, without)
	h.env.RunCapture = func(_ context.Context, argv []string, _ io.Reader, stderr io.Writer) (int, []byte, error) {
		c.calls++
		if c.calls == 1 {
			if !slices.Contains(argv, "--include-title") {
				t.Error("client did not opt in to title")
			}
			_, _ = io.WriteString(stderr, "agentd: usage: ctl thread-status --thread ID [--repo R]")
			return ExitUsage, nil, nil
		}
		if slices.Contains(argv, "--include-title") {
			t.Error("read-only compatibility retry sent the unsupported flag")
		}
		return ExitOK, without, nil
	}
	h.mustRun(ExitOK, statusArgs()...)
	if c.calls != 2 || !bytes.Equal(h.stdout.Bytes(), without) {
		t.Fatalf("old host status changed, calls %d, result %q", c.calls, h.stdout.String())
	}
}

// A host with default titles off answers as v2.119.1 did, without any title.
// This client relays that result and exit unchanged on both routes, and never
// treats the missing title as an error.
func TestThreadStartUntitledHostResults(t *testing.T) {
	raw, err := os.ReadFile("../agentd/testdata/codex-untitled-launch-2.119.1.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]struct{ Result json.RawMessage }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	ran := 0
	for name, tc := range cases {
		if !strings.HasPrefix(name, "ordinary/") {
			continue
		}
		ran++
		for _, route := range []string{"exec", "api"} {
			t.Run(route+"/"+name, func(t *testing.T) {
				var want apiv1.ThreadLaunchResult
				if err := json.Unmarshal(tc.Result, &want); err != nil {
					t.Fatal(err)
				}
				exit := apiv1.ThreadLaunchExit(want.Outcome)
				var h *harness
				if route == "exec" {
					h, _ = threadHarness(t, runningOn(codexHostView(""), "talosw02"), exit, append(slices.Clone([]byte(tc.Result)), '\n'))
				} else {
					h, _ = threadAPIHarness(t, serveThread(http.StatusOK, tc.Result))
				}
				h.mustRun(exit, codexThreadArgs(h)...)
				if got := threadResult(t, h); !reflect.DeepEqual(got, want) || got.Title != "" {
					t.Fatalf("relayed %+v, host said %+v", got, want)
				}
			})
		}
	}
	if ran == 0 {
		t.Fatal("no recorded launches")
	}
}
