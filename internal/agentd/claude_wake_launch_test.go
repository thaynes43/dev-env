package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestClaudeWakeIsBoundToProjectedTUILaunches(t *testing.T) {
	for _, mode := range []string{protocol.ModeLocal, protocol.ModeRemote, protocol.ModeTask} {
		t.Run(mode, func(t *testing.T) {
			settings, session, ws := launchFixture(t)
			settings.ClaudeLiveFile = filepath.Join(t.TempDir(), "synthetic-projection.json")
			session.Mode = mode
			first, err := BuildLaunch(settings, session, ws, "first", rescueNow)
			if err != nil {
				t.Fatal(err)
			}
			resumed, err := BuildResume(settings, session, ws, first, "resumed", rescueNow.Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range []Launch{first, resumed} {
				if (l.ClaudeWakeConfigDir != "") != (mode != protocol.ModeTask) {
					t.Errorf("wake binding in mode %s, resume %v: %v", mode, l.Resume, l.ClaudeWakeConfigDir != "")
				}
			}
			settings.ClaudeLiveFile = ""
			owned, err := BuildLaunch(settings, session, ws, "owned", rescueNow)
			if err != nil || owned.ClaudeWakeConfigDir != "" {
				t.Fatalf("pod-owned or static login got a projection hook: %v", err)
			}
		})
	}

	settings, session, _, request, runner, _ := explicitFixture(t)
	settings.ClaudeLiveFile = filepath.Join(t.TempDir(), "synthetic-projection.json")
	credentials, err := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{
		"accessToken": "synthetic-explicit-access", "expiresAt": explicitNow.Add(time.Hour).UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, filepath.Join(settings.ClaudeConfigDir, credentialsFileName), credentials)
	explicitStart(t, settings, session, request, runner)
	var l Launch
	if err := readJSONFile(settings.statePath(resumeFile), &l); err != nil ||
		l.ExplicitClaudeRC == nil || l.ClaudeWakeConfigDir != settings.ClaudeConfigDir || !claudeWakeUsesFileLogin(l) {
		t.Fatalf("explicit RC did not receive the file-login wake binding: %v", err)
	}
}

func TestClaudeWakeRunTUISettingsAndWriteFailure(t *testing.T) {
	scrubClusterEnv(t)
	// The parent may be a session pod. Only the explicit launch enables tmp hooks.
	t.Setenv(protocol.PodUIDEnv, "12345678-abcd-4321-bcde-0123456789ab")
	t.Setenv(protocol.TmpLimitEnv, "8589934592")
	for _, fail := range []bool{false, true} {
		name := "settings available"
		if fail {
			name = "write refused"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			runtimeDir := filepath.Join(root, "runtime's directory")
			if err := os.Mkdir(runtimeDir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
			staleHold := filepath.Join(runtimeDir, claudeHoldFile)
			if err := os.WriteFile(staleHold, []byte("earlier launch"), 0o600); err != nil {
				t.Fatal(err)
			}
			if fail {
				if err := os.WriteFile(stateDir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			userConfig := filepath.Join(root, "config")
			if err := os.Mkdir(userConfig, 0o700); err != nil {
				t.Fatal(err)
			}
			userSettings := filepath.Join(userConfig, "settings.json")
			original := []byte("{\"synthetic\":true}\n")
			if err := os.WriteFile(userSettings, original, 0o600); err != nil {
				t.Fatal(err)
			}
			captureArgs, captureSettings := filepath.Join(root, "args"), filepath.Join(root, "settings-capture")
			script := filepath.Join(root, "synthetic-cli")
			body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(captureArgs) +
				"\nif [ \"$1\" = --settings ]; then /bin/cp \"$2\" " + shellQuote(captureSettings) + "; fi\n"
			if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			l := Launch{Provider: protocol.AgentClaude, TUI: true, ConversationID: wakeConversation,
				Argv:   []string{script, "--session-id", wakeConversation},
				Unset:  append(append([]string{}, unsetForRemote...), protocol.PodUIDEnv, protocol.TmpLimitEnv),
				BootID: "fixture-boot", Dir: root, ClaudeWakeConfigDir: userConfig, LogPath: filepath.Join(root, "session.log")}
			devnull, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = devnull.Close() }()
			var pane bytes.Buffer
			if rc := runTUI(l, stateDir, devnull, &pane, nil, time.Second, nil); rc != 0 {
				t.Fatalf("CLI launch returned %d", rc)
			}
			argv, err := os.ReadFile(captureArgs)
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(userSettings)
			if err != nil || !bytes.Equal(after, original) {
				t.Fatal("user settings changed")
			}
			if fail {
				if strings.Contains(string(argv), "--settings") || !strings.Contains(pane.String(), "Claude wake settings could not be written") {
					t.Fatal("the failed settings write should be reported and the CLI should start")
				}
				return
			}
			lines := strings.Split(string(argv), "\n")
			if len(lines) < 4 || lines[0] != "--settings" || lines[2] != "--session-id" || lines[3] != wakeConversation {
				t.Fatal("CLI did not get the launch settings before its original arguments")
			}
			var launch claudeWakeLaunch
			if err := readClaudeWakeJSON(stateDir, claudeWakeLaunchFile, &launch); err != nil ||
				launch.Conversation != wakeConversation || launch.CLI.Pid <= 0 || !launch.FileLogin || launch.HoldBoot != l.BootID {
				t.Fatalf("runner did not record the launched CLI identity: %v", err)
			}
			var stored struct {
				Hooks map[string][]claudeWakeMatcher
			}
			raw, err := os.ReadFile(captureSettings)
			if err != nil || json.Unmarshal(raw, &stored) != nil {
				t.Fatalf("could not read launch settings: %v", err)
			}
			for event, matcher := range map[string]string{"StopFailure": authErrorCode, "SessionStart": "resume"} {
				got := stored.Hooks[event]
				if len(got) != 1 || got[0].Matcher != matcher || len(got[0].Hooks) != 1 {
					t.Fatalf("wrong launch hook for %s", event)
				}
				command := got[0].Hooks[0]
				if command.Type != "command" || !command.AsyncRewake || command.Timeout != 86700 ||
					!strings.Contains(command.Command, " claude-wake-hook --state-dir "+shellQuote(stateDir)) ||
					!strings.Contains(command.Command, " --launch "+shellQuote(launch.ID)+" ") {
					t.Fatalf("invalid launch command for %s", event)
				}
			}
			if len(stored.Hooks) != 5 {
				t.Fatalf("launch settings have %d hook events, want 5", len(stored.Hooks))
			}
			for _, event := range []string{"PostToolBatch", "UserPromptSubmit", "SubagentStart"} {
				hold := stored.Hooks[event]
				if len(hold) != 1 || hold[0].Matcher != "" || len(hold[0].Hooks) != 1 {
					t.Fatalf("the %s hold is missing", event)
				}
				command := hold[0].Hooks[0]
				if command.AsyncRewake || command.Timeout != 240 || command.StatusMessage == "" ||
					!strings.HasPrefix(command.Command, "if [ -f "+shellQuote(staleHold)) ||
					!strings.HasSuffix(command.Command, "; exit 0") {
					t.Fatalf("the %s hold does not use the synchronous, fail-open boundary", event)
				}
			}
			if _, err := os.Stat(staleHold); !os.IsNotExist(err) {
				t.Fatal("an earlier launch's hold file remained")
			}
			if _, err := os.Stat(lines[1]); !os.IsNotExist(err) {
				t.Fatal("temporary launch settings remained after CLI exit")
			}
		})
	}
}

func TestClaudeWakeRejectsCallbackAndStateErrors(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	rg.at(failed.Add(time.Minute))
	rg.generation(2)
	valid := rg.callback("StopFailure")
	payload, err := json.Marshal(valid.callback)
	if err != nil {
		t.Fatal(err)
	}
	nativeChild := valid.callback
	nativeChild.AgentID = "synthetic-child"
	child, err := json.Marshal(nativeChild)
	if err != nil {
		t.Fatal(err)
	}

	examples := []struct {
		name  string
		args  []string
		input string
	}{
		{"unknown argument", []string{"--ignore"}, string(payload)},
		{"subagent callback", []string{"--state-dir", rg.s.StateDir, "--launch", rg.launch.ID}, string(child)},
		{"invalid callback", []string{"--state-dir", rg.s.StateDir, "--launch", rg.launch.ID}, "not JSON"},
		{"oversize callback", []string{"--state-dir", rg.s.StateDir, "--launch", rg.launch.ID}, strings.Repeat(" ", claudeWakeInputSize+1)},
		{"missing state", []string{"--state-dir", t.TempDir(), "--launch", rg.launch.ID}, string(payload)},
		{"wrong launch", []string{"--state-dir", rg.s.StateDir, "--launch", "other-cli"}, string(payload)},
	}
	for _, example := range examples {
		t.Run(example.name, func(t *testing.T) {
			var output bytes.Buffer
			args := append(example.args, "--parent", strconv.Itoa(os.Getppid()))
			if code := RunClaudeWake(context.Background(), args, strings.NewReader(example.input), &output); code != 1 || output.Len() != 0 {
				t.Fatal("an invalid invocation produced a wake")
			}
		})
	}
}
