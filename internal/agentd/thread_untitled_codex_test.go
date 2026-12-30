package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// untitledTrace is one launch without --title: the result it printed and every
// host operation it made, in order. Paths are replaced, times are the fake clock's.
type untitledTrace struct {
	Result json.RawMessage `json:"result"`
	Calls  []string        `json:"calls"`
}

// untitledCases are launches without --title. A "coordinator" case runs on the
// reserved workbench host. The preview starts as a full handoff match.
var untitledCases = []struct {
	name  string
	setup func(*threadFake, *codexThreadDeps, *CodexThreadRequest, *untitledRun)
}{
	{"exact preview", nil},
	{"partial preview", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) {
		f.all[0].Preview = "Make a worktree"
	}},
	{"empty preview", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) { f.all[0].Preview = "" }},
	{"partial preview at the end of the wait", func(f *threadFake, _ *codexThreadDeps, req *CodexThreadRequest, u *untitledRun) {
		f.all[0].Preview, req.Wait, u.appearsAt = "Make a worktree", 4*time.Second, 3
	}},
	{"exact preview at the end of the wait", func(_ *threadFake, _ *codexThreadDeps, req *CodexThreadRequest, u *untitledRun) {
		req.Wait, u.appearsAt = 4*time.Second, 3
	}},
	{"second poll", func(_ *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, u *untitledRun) { u.appearsAt = 2 }},
	{"no thread appears", func(f *threadFake, _ *codexThreadDeps, req *CodexThreadRequest, _ *untitledRun) {
		f.all, req.Wait = f.all[1:], 6*time.Second
	}},
	{"two candidates", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) {
		other := f.all[0]
		other.ID = twoThread
		f.all = append(f.all, other)
	}},
	{"hidden source", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) {
		f.all[0].Source, f.shown = "exec", f.shown[1:]
	}},
	{"two list errors", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) { f.listErrs = 2 }},
	{"three list errors", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) { f.listErrs = 3 }},
	{"turn failed", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) {
		f.turns = []codexTurnObservation{{TurnID: turnID, Status: "failed"}}
	}},
	{"turn without a message", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) {
		f.turns = []codexTurnObservation{{TurnID: turnID, Status: "completed"}}
	}},
	{"response pending", func(f *threadFake, _ *codexThreadDeps, req *CodexThreadRequest, _ *untitledRun) {
		f.turns, req.Wait = []codexTurnObservation{{TurnID: turnID, Status: "inProgress"}}, 6*time.Second
	}},
	{"caller cancels after the launch", func(_ *threadFake, d *codexThreadDeps, _ *CodexThreadRequest, u *untitledRun) {
		u.appearsAt = 2
		d.sleep = func(ctx context.Context, _ time.Duration) error { u.cancel(); return ctx.Err() }
	}},
	{"name consumed", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) {
		f.state = "name-consumed"
	}},
	{"launch unconfirmed", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) { f.state = "garbage" }},
	{"trust refused", func(_ *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, u *untitledRun) {
		u.trustErr = errCodexTrustUnconfirmed
	}},
	{"unpaired", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) { f.unpaired = true }},
	{"no access", func(f *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, _ *untitledRun) { f.noAccess = true }},
	{"no repo", func(_ *threadFake, _ *codexThreadDeps, req *CodexThreadRequest, _ *untitledRun) { req.Repo = "absent" }},
	{"title write fails", func(_ *threadFake, _ *codexThreadDeps, _ *CodexThreadRequest, u *untitledRun) {
		u.titleErr = errors.New("lost acknowledgement")
	}},
}

// untitledRun holds what a case changes besides the fake host.
type untitledRun struct {
	appearsAt          int // the poll that first shows the new thread; 0 is the first
	trustErr, titleErr error
	cancel             context.CancelFunc
}

// untitledTraces runs every case on both routes.
func untitledTraces(t *testing.T) map[string]untitledTrace {
	t.Helper()
	traces := map[string]untitledTrace{}
	for _, route := range []string{"ordinary", "coordinator"} {
		for _, tc := range untitledCases {
			s, sess, cwd := threadHost(t)
			req := goodThreadRequest()
			if route == "coordinator" {
				meta, bound, coord := coordinatorEntryFixture()
				s.WorkbenchPod, s.CodexCoordinatorHost, s.CodexCoordinatorUID, s.PodUID = meta.WorkbenchPod, meta.CodexCoordinatorHost, meta.CodexCoordinatorUID, meta.PodUID
				sess.Name, sess.SessionUID, req = bound.Name, bound.SessionUID, coord
			}
			f := newThreadFake(cwd)
			f.all[0].Preview = req.Handoff
			d := f.deps()
			ctx, cancel := context.WithCancel(context.Background())
			u := &untitledRun{cancel: cancel}
			if tc.setup != nil {
				tc.setup(f, &d, &req, u)
			}
			calls := []string{}
			record := func(call string) { calls = append(calls, call) }
			list, turn, launch, polls := d.list, d.turn, d.launch, 0
			d.list = func(ctx context.Context, s Settings, pid int, cwd string, all bool) ([]codexThreadSummary, error) {
				kind := "list default"
				if all {
					kind = "list all"
				}
				record(kind)
				threads, err := list(ctx, s, pid, cwd, all)
				if all && len(f.launches) == 1 {
					if polls++; polls < u.appearsAt {
						threads = threads[1:]
					}
				}
				return threads, err
			}
			d.turn = func(ctx context.Context, s Settings, pid int, id string) (codexTurnObservation, error) {
				record("turn " + id)
				return turn(ctx, s, pid, id)
			}
			d.launch = func(ctx context.Context, call codexWrapperCall) ([]byte, error) {
				record("launch")
				return launch(ctx, call)
			}
			d.trust = func(context.Context, Settings, int, string) error {
				record("trust")
				return u.trustErr
			}
			recordTitleCalls(&d, record, u)
			raw, err := json.Marshal(startCodexThread(ctx, s, sess, req, d))
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			traces[route+"/"+tc.name] = untitledTrace{
				Result: json.RawMessage(strings.ReplaceAll(string(raw), s.Home, "/home/dev")), Calls: calls,
			}
		}
	}
	return traces
}

// recordTitleCalls records every title operation. The default title is already
// in use on this host and every lock is held elsewhere, so a launch that looks
// at either one cannot pass unnoticed.
func recordTitleCalls(d *codexThreadDeps, record func(string), u *untitledRun) {
	d.title = func(_ context.Context, _ Settings, _ int, id, _, title string) error {
		record("title " + id + " " + title)
		return u.titleErr
	}
	d.listNames = func(context.Context, Settings, int) ([]codexThreadNameMetadata, error) {
		record("list names")
		return []codexThreadNameMetadata{
			{ID: oldThread, Name: "GPT | dev-env " + goodThreadRequest().Name},
			{ID: twoThread, Name: codexCoordinatorTitle},
		}, nil
	}
	d.lockTitle = func(_ Settings, key string) (func(), error) {
		record("lock " + key)
		return nil, errCodexThreadTitleBusy
	}
}

// With default titles off a launch without --title is v2.119.1's launch: the
// same result, phases, times, title and host operations. The recorded file is
// the output of these cases on tag v2.119.1, whose fixture differs only in
// recordTitleCalls: that release had one title dependency, without a title
// argument, and neither a name listing nor title locks.
func TestCodexUntitledLaunchMatchesV2119(t *testing.T) {
	raw, err := os.ReadFile("testdata/codex-untitled-launch-2.119.1.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]untitledTrace
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	got := untitledTraces(t)
	if len(got) != len(want) || len(want) != 2*len(untitledCases) {
		t.Fatalf("%d cases ran, %d are recorded", len(got), len(want))
	}
	for name, trace := range got {
		var gotResult, wantResult any
		if err := errors.Join(json.Unmarshal(trace.Result, &gotResult), json.Unmarshal(want[name].Result, &wantResult)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(gotResult, wantResult) {
			t.Errorf("%s: result\n%s\nv2.119.1 gave\n%s", name, trace.Result, want[name].Result)
		}
		if !slices.Equal(trace.Calls, want[name].Calls) {
			t.Errorf("%s: host operations\n%q\nv2.119.1 made\n%q", name, trace.Calls, want[name].Calls)
		}
	}
}

// The switch decides only the title of a launch without --title. An explicit
// title keeps its locks, its duplicate check and its write either way.
func TestCodexDefaultTitleSwitch(t *testing.T) {
	explicit := "Astra | Goodreads"
	for _, tc := range []struct {
		name            string
		on, coordinator bool
		title           *string
		want            string
		locked          bool
	}{
		{"off", false, false, nil, "", false},
		{"off, explicit", false, false, &explicit, explicit, true},
		{"on", true, false, nil, "GPT | dev-env " + goodThreadRequest().Name, true},
		{"on, explicit", true, false, &explicit, explicit, true},
		{"coordinator off", false, true, nil, "GPT | Dev-env coordinator 2", false},
		{"coordinator off, explicit", false, true, &explicit, explicit, true},
		{"coordinator on", true, true, nil, "GPT | dev-env " + goodThreadRequest().Name, true},
		{"coordinator on, explicit", true, true, &explicit, explicit, true},
	} {
		for _, duplicate := range []bool{false, true} {
			name := tc.name
			if duplicate {
				name += ", title in use"
			}
			t.Run(name, func(t *testing.T) {
				s, sess, cwd := threadHost(t)
				req := goodThreadRequest()
				if tc.coordinator {
					meta, bound, coord := coordinatorEntryFixture()
					s.WorkbenchPod, s.CodexCoordinatorHost, s.CodexCoordinatorUID, s.PodUID = meta.WorkbenchPod, meta.CodexCoordinatorHost, meta.CodexCoordinatorUID, meta.PodUID
					sess.Name, sess.SessionUID, req = bound.Name, bound.SessionUID, coord
				}
				s.CodexDefaultTitles, req.Title = tc.on, tc.title
				f := newThreadFake(cwd)
				f.all[0].Preview = req.Handoff
				d := f.deps()
				var written, locks []string
				listings := 0
				d.title = func(_ context.Context, _ Settings, _ int, id, _, title string) error {
					if id != newThread {
						t.Errorf("wrote a title to %s, which this launch did not create", id)
					}
					written = append(written, title)
					return nil
				}
				d.listNames = func(context.Context, Settings, int) ([]codexThreadNameMetadata, error) {
					listings++
					if !duplicate {
						return nil, nil
					}
					return []codexThreadNameMetadata{{ID: oldThread, Name: strings.ToUpper(tc.want)}}, nil
				}
				d.lockTitle = func(_ Settings, key string) (func(), error) {
					locks = append(locks, key)
					return func() {}, nil
				}
				got := startCodexThread(context.Background(), s, sess, req, d)
				if tc.locked && duplicate {
					if got.Outcome != apiv1.ThreadFailed || got.Error == nil || got.Error.Code != "title_duplicate" || len(f.launches) != 0 || len(written) != 0 {
						t.Fatalf("a title in use must refuse this launch: %s/%+v, launches %d, titles %q", got.Outcome, got.Error, len(f.launches), written)
					}
					return
				}
				var wantWritten, wantLocks []string
				wantListings := 0
				if tc.want != "" {
					wantWritten = []string{tc.want}
				}
				if tc.locked {
					wantLocks = []string{codexTitleKey(tc.want), codexBindingKey(cwd, req.Handoff), "thread:" + newThread}
					wantListings = 1
				}
				if got.Outcome != apiv1.ThreadResponded || got.Error != nil || got.Title != "" || len(f.launches) != 1 ||
					!slices.Equal(written, wantWritten) || !slices.Equal(locks, wantLocks) || listings != wantListings {
					t.Fatalf("result %s/%+v, launches %d, titles %q, locks %q, listings %d", got.Outcome, got.Error, len(f.launches), written, locks, listings)
				}
			})
		}
	}
}

// A second launch of the same request starts while the first one still waits for
// its thread, on the real lock file. Off, both start, as in v2.119.1. On, the
// title lock or the binding lock refuses the second.
func TestCodexEqualLaunchesOnOneHost(t *testing.T) {
	for _, tc := range []struct {
		name       string
		on         bool
		secondName string
		code       string
	}{
		{"off, same default title", false, goodThreadRequest().Name, ""},
		{"off, same handoff", false, "another-name", ""},
		{"on, same default title", true, goodThreadRequest().Name, "title_busy"},
		{"on, same handoff", true, "another-name", "thread_binding_busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sess, cwd := threadHost(t)
			s.CodexDefaultTitles = tc.on
			newLaunch := func() (*threadFake, codexThreadDeps) {
				f := newThreadFake(cwd)
				f.all[0].Preview = goodThreadRequest().Handoff
				d := f.deps()
				d.lockTitle = lockCodexThreadTitle
				return f, d
			}
			first, d := newLaunch()
			second, secondDeps := newLaunch()
			var secondResult apiv1.ThreadLaunchResult
			list, waiting := d.list, true
			d.list = func(ctx context.Context, s Settings, pid int, cwd string, all bool) ([]codexThreadSummary, error) {
				if all && len(first.launches) == 1 && waiting {
					waiting = false
					req := goodThreadRequest()
					req.Name = tc.secondName
					secondResult = startCodexThread(ctx, s, sess, req, secondDeps)
					return nil, nil
				}
				return list(ctx, s, pid, cwd, all)
			}
			firstResult := startCodexThread(context.Background(), s, sess, goodThreadRequest(), d)
			if firstResult.Outcome != apiv1.ThreadResponded || len(first.launches) != 1 {
				t.Fatalf("first launch: %s/%+v", firstResult.Outcome, firstResult.Error)
			}
			if tc.code == "" {
				if secondResult.Outcome != apiv1.ThreadResponded || secondResult.Error != nil || len(second.launches) != 1 {
					t.Fatalf("second launch: %s/%+v, launches %d", secondResult.Outcome, secondResult.Error, len(second.launches))
				}
				if first.titleWrites+second.titleWrites != 0 {
					t.Fatal("an untitled launch wrote a title")
				}
				if _, err := os.Stat(s.statePath(codexThreadTitleLock)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("an untitled launch opened the title lock file: %v", err)
				}
				return
			}
			if secondResult.Outcome != apiv1.ThreadFailed || secondResult.Error == nil || secondResult.Error.Code != tc.code || len(second.launches) != 0 {
				t.Fatalf("second launch: %s/%+v, launches %d", secondResult.Outcome, secondResult.Error, len(second.launches))
			}
		})
	}
}

// A host where titles were on keeps them: status still reports the name, and
// turning the switch off neither writes nor refuses anything for that thread.
func TestCodexTitledThreadWithSwitchOff(t *testing.T) {
	const name = "Sol | dev-env earlier-task"
	for _, on := range []bool{false, true} {
		s, sess, cwd := threadHost(t)
		s.CodexDefaultTitles = on
		f := newThreadFake(cwd)
		f.launches = make([]codexWrapperCall, 1)
		f.turns = f.turns[2:]
		d := f.deps()
		d.readName = func(_ context.Context, _ Settings, _ int, id, _ string) (string, error) {
			if id != newThread {
				t.Errorf("read the name of %s", id)
			}
			return name, nil
		}
		got := observeCodexThread(context.Background(), s, sess, CodexThreadStatusRequest{ThreadID: newThread, IncludeTitle: true}, d)
		if got.Outcome != apiv1.ThreadResponded || got.Error != nil || got.Title != name || f.titleWrites != 0 {
			t.Fatalf("on=%t: %s/%+v, title %q, writes %d", on, got.Outcome, got.Error, got.Title, f.titleWrites)
		}
	}
}

func TestCodexDefaultTitlesSettingDefaultsOff(t *testing.T) {
	for value, want := range map[string]bool{"": false, "true": true, "false": false, "1": false, "TRUE": false, " true": false} {
		s, err := LoadSettings(func(key string) string {
			switch key {
			case "HOME":
				return "/home/dev"
			case "AGENTD_ENABLE_CODEX_DEFAULT_TITLES":
				return value
			}
			return ""
		})
		if err != nil || s.CodexDefaultTitles != want {
			t.Errorf("%q: default titles %t, error %v, want %t", value, s.CodexDefaultTitles, err, want)
		}
	}
}
