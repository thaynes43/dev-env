package agentrun

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func claudeSizeArgs(h *harness, command string, extra ...string) []string {
	args := rcArgs(h, extra...)
	args[0] = command
	return args
}

type launchSizeOutput struct {
	Outcome     string
	SessionName string
	Size        json.RawMessage
	Error       *apiv1.RCLaunchError
}

func readLaunchSizeOutput(t *testing.T, h *harness) launchSizeOutput {
	t.Helper()
	var result launchSizeOutput
	if err := json.Unmarshal(h.stdout.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestClaudeLaunchSize(t *testing.T) {
	const legacyRequest = `{"project":"sample","repo":"","agent":"claude","mode":"remote","model":"claude-opus-5-5","idempotencyKey":"agent-run-testkey"}`
	for _, command := range []string{"rc", "thread"} {
		for _, tc := range []struct {
			name, flag, readBack, wantSize string
			exit                           int
		}{
			{"default", "", "M", "", ExitOK},
			{"small", "s", "S", "S", ExitOK},
			{"medium", "M", "M", "M", ExitOK},
			{"large", "L", "L", "L", ExitOK},
			{"mismatch", "L", "M", "", ExitUnconfirmed},
			{"missing echo", "L", "", "", ExitUnconfirmed},
		} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				h := newHarness(t)
				rcServe(h, http.StatusCreated, func(int) apiv1.Session {
					v := rcView(5)
					v.Size = tc.readBack
					return v
				}, http.StatusAccepted)
				wantBody := legacyRequest
				args := claudeSizeArgs(h, command)
				if tc.flag != "" {
					args = append(args, "--size", tc.flag)
					wantBody = strings.Replace(wantBody, `"idempotencyKey"`, `"size":"`+strings.ToUpper(tc.flag)+`","idempotencyKey"`, 1)
				}
				wantExit := tc.exit
				if command == "thread" && wantExit == ExitOK {
					wantExit = ExitPending
				}
				h.mustRun(wantExit, args...)
				if reqs := h.api.requests(); len(reqs) == 0 || string(reqs[0].body) != wantBody {
					t.Fatal("unexpected create request")
				}
				res := readLaunchSizeOutput(t, h)
				if tc.wantSize == "" && res.Size != nil || tc.wantSize != "" && string(res.Size) != `"`+tc.wantSize+`"` {
					t.Fatalf("size = %s, want %q", res.Size, tc.wantSize)
				}
				if tc.exit == ExitUnconfirmed && (res.Outcome != "unconfirmed" || res.Error == nil || res.Error.Code != "status_unavailable" || len(h.api.requests()) != 1) {
					t.Fatal("unverified create must be unconfirmed and stop before polling or handoff", res)
				}
				if tc.flag == "" {
					var legacy any
					if command == "rc" {
						legacy = rcResult(t, h)
					} else {
						legacy = threadResult(t, h)
					}
					want, err := json.Marshal(legacy)
					if err != nil || !bytes.Equal(append(want, '\n'), h.stdout.Bytes()) {
						t.Fatal("launch output changed for an old reader")
					}
				}
			})
		}
	}
}

func TestClaudeLaunchSizeKeyConflict(t *testing.T) {
	for _, command := range []string{"rc", "thread"} {
		t.Run(command, func(t *testing.T) {
			h := newHarness(t)
			rcServe(h, http.StatusCreated, func(int) apiv1.Session {
				v := rcView(5)
				v.Size = "M"
				return v
			}, http.StatusAccepted)
			firstExit := ExitOK
			if command == "thread" {
				firstExit = ExitPending
			}
			h.mustRun(firstExit, claudeSizeArgs(h, command, "--idempotency-key", "prior-key", "--size", "M")...)
			first := readLaunchSizeOutput(t, h)
			previousRequests := len(h.api.requests())
			if first.SessionName == "" || string(first.Size) != `"M"` {
				t.Fatal("first create must establish the session and size", first)
			}
			h.api.handle = func(w http.ResponseWriter, r *http.Request, b []byte) {
				if r.Method == http.MethodPost && r.URL.Path == apiv1.SessionsPath {
					apiError(w, http.StatusConflict, apiv1.CodeConflict, "key already created a session with size M")
					return
				}
				t.Error("size conflict must stop before polling or handoff")
				w.WriteHeader(http.StatusNotFound)
			}
			h.mustRun(ExitFailed, claudeSizeArgs(h, command, "--idempotency-key", "prior-key", "--size", "L")...)
			res := readLaunchSizeOutput(t, h)
			if res.Outcome != "failed" || res.Error == nil || res.Error.Code != "request_conflict" || res.Error.Message != "The idempotency key conflicts with the launch request" || res.SessionName != "" || res.Size != nil {
				t.Fatal("expected a plain conflict without a confirmed session or size", res)
			}
			reqs := h.api.requests()[previousRequests:]
			if len(reqs) != 1 {
				t.Fatalf("made %d requests, want 1", len(reqs))
			}
			if req := decodeCreate(t, reqs[0].body); req.IdempotencyKey != "prior-key" || req.Size != "L" {
				t.Fatal("retry did not send the requested key and size")
			}
		})
	}
}

func TestLaunchSizeLocalValidation(t *testing.T) {
	h := newHarness(t)
	for _, command := range []string{"rc", "thread"} {
		for _, size := range []string{"XL", ""} {
			h.mustRun(ExitUsage, claudeSizeArgs(h, command, "--size", size)...)
			res := readLaunchSizeOutput(t, h)
			if res.Error == nil || res.Error.Code != "invalid_input" || res.Error.Message != "--size must be S, M or L." {
				t.Fatal("expected a size usage error", res)
			}
		}
	}
	for _, size := range []string{"L", ""} {
		h.mustRun(ExitUsage, codexThreadArgs(h, "--size", size)...)
		res := threadResult(t, h)
		if res.Error == nil || res.Error.Code != "invalid_input" || res.Error.Message != "The Codex host already has its size." {
			t.Fatal("expected a Codex size refusal", res)
		}
	}
	if len(h.api.requests()) != 0 || len(h.ran) != 0 {
		t.Fatal("invalid size reached the API or a subprocess")
	}
}

func TestClaudeLaunchSizeHelp(t *testing.T) {
	for _, command := range []string{"rc", "thread"} {
		h := newHarness(t)
		h.mustRun(ExitOK, command, "start", "--help")
		for _, phrase := range []string{"[--size S|M|L]", "default M", "L reserves 1 CPU and", "6Gi of"} {
			if !strings.Contains(h.stdout.String(), phrase) {
				t.Errorf("%s start help lacks %q", command, phrase)
			}
		}
		const keyWording = "While that session is unfinished, the same key with a different request, such as another --size, is refused. Once it has finished, the key can be used again."
		if !strings.Contains(strings.Join(strings.Fields(h.stdout.String()), " "), keyWording) {
			t.Errorf("%s start help lacks %q", command, keyWording)
		}
	}
}
