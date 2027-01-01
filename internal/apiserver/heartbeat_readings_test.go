package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestHeartbeatResourceReadingsAreOptional(t *testing.T) {
	f := newFixture(t)
	const name = "reading"
	token := f.sessionPod(name, "full", 0)
	at := f.now.Format(time.RFC3339)
	memory := `{"currentBytes":0,"limitBytes":4294967296,"observedAt":"` + at + `","podUID":"body-pod"}`
	home := `{"version":1,"state":"ok","observedAt":"` + at + `","bytes":{"state":"ok","total":100,"available":60},"inodes":{"state":"ok","total":80,"available":50}}`
	send := func(t *testing.T, rawMemory, rawHome string) *v1alpha1.AgentStatus {
		t.Helper()
		fields := map[string]any{"session": name, "agent": map[string]string{"state": "busy"}, "podUID": "body-pod"}
		if rawMemory != "" {
			fields["sessionMemory"] = json.RawMessage(rawMemory)
		}
		if rawHome != "" {
			fields["homeHeadroom"] = json.RawMessage(rawHome)
		}
		w := f.do(http.MethodPost, protocol.HeartbeatPath(name), token, fields)
		if w.Code != http.StatusOK {
			t.Fatalf("heartbeat failed: %d %s", w.Code, w.Body.String())
		}
		a := f.session(name).Status.Agent
		if a == nil || a.Status != "busy" || a.LastHeartbeat == nil || !a.LastHeartbeat.Time.Equal(f.now) || a.PodUID != f.auth[token].PodUID {
			t.Fatalf("liveness or authenticated identity missing: %+v", a)
		}
		return a
	}
	a := send(t, memory, home)
	if a.SessionMemory == nil || a.SessionMemory.CurrentBytes != 0 || a.SessionMemory.LimitBytes != 4<<30 ||
		a.HomeHeadroom == nil || a.HomeHeadroom.Bytes.Available != 60 || a.HomeHeadroom.Inodes.Total != 80 {
		t.Fatalf("readings missing: %+v", a)
	}
	for _, malformed := range []string{
		"", `false`, `{"limitBytes":5,"observedAt":"` + at + `"}`,
		`{"currentBytes":-1,"limitBytes":5,"observedAt":"` + at + `"}`,
		`{"currentBytes":2,"limitBytes":1125899906842625,"observedAt":"` + at + `"}`,
		`{"currentBytes":2,"limitBytes":"max","observedAt":"` + at + `"}`,
	} {
		if a := send(t, malformed, home); a.SessionMemory != nil || a.HomeHeadroom == nil {
			t.Fatalf("bad memory %s affected another reading: %+v", malformed, a)
		}
	}
	for _, malformed := range []string{
		`{"observedAt":99}`,
		`{"version":1,"state":"ok","observedAt":"` + at + `","bytes":{"state":"ok","total":100},"inodes":{"state":"ok","total":80}}`,
		`{"version":1,"state":"unreadable","observedAt":"` + at + `","reason":"timeout"}`,
	} {
		if a := send(t, memory, malformed); a.SessionMemory == nil || a.HomeHeadroom != nil {
			t.Fatalf("bad HOME %s affected another reading: %+v", malformed, a)
		}
	}
	if a := send(t, "", ""); a.SessionMemory != nil || a.HomeHeadroom != nil {
		t.Fatalf("old agentd left readings behind: %+v", a)
	}
}

func TestHeartbeatResourceReadingsStayWholeAcrossConcurrentPatch(t *testing.T) {
	for _, pod := range []string{"same", "different"} {
		t.Run(pod, func(t *testing.T) {
			f := newFixture(t)
			const name = "reading-race"
			token := f.sessionPod(name, "full", 0)
			path := protocol.HeartbeatPath(name)
			repeat := status(name)
			repeat.SessionMemory = &protocol.CodexHostMemory{CurrentBytes: 12, LimitBytes: 48, ObservedAt: f.now}
			repeat.SessionTmp = &protocol.SessionTmp{UsedBytes: 9, LimitBytes: 10, Complete: false, ObservedAt: f.now}
			repeat.HomeHeadroom = &protocol.HomeHeadroom{
				Version: 1, State: protocol.HeadroomUnknown, Reason: protocol.HeadroomReasonInodesInvalid, ObservedAt: f.now,
				Bytes: &protocol.HeadroomFigure{State: protocol.HeadroomOK, Total: 100, Available: 55},
			}
			if w := f.do(http.MethodPost, path, token, repeat); w.Code != http.StatusOK {
				t.Fatal(w.Code, w.Body.String())
			}
			before := f.session(name).Status.Agent
			if before.SessionMemory == nil || before.SessionTmp == nil || before.HomeHeadroom == nil {
				t.Fatal("original heartbeat omitted readings")
			}
			f.now = f.now.Add(time.Minute)
			repeat.HomeHeadroom.ObservedAt = f.now
			repeat.SessionTmp.ObservedAt = f.now
			f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				fresh := f.session(name)
				other := fresh.Status.Agent
				if pod == "different" {
					other.PodUID = "other-pod"
				}
				other.SessionMemory.CurrentBytes, other.SessionMemory.LimitBytes = 24, 96
				other.SessionTmp.UsedBytes, other.SessionTmp.LimitBytes, other.SessionTmp.Complete = 19, 20, true
				other.HomeHeadroom.Bytes.Total, other.HomeHeadroom.Bytes.Available = 500, 200
				other.HomeHeadroom.Inodes = &v1alpha1.HomeHeadroomFigure{Total: 700, Available: 400}
				if err := c.SubResource(sub).Update(ctx, fresh); err != nil {
					return err
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}})
			if w := f.do(http.MethodPost, path, token, repeat); w.Code != http.StatusOK {
				t.Fatal(w.Code, w.Body.String())
			}
			got := f.session(name).Status.Agent
			before.HomeHeadroom.ObservedAt = metav1.NewMicroTime(f.now)
			before.SessionTmp.ObservedAt = metav1.NewMicroTime(f.now)
			if got.PodUID != before.PodUID || !apiequality.Semantic.DeepEqual(got.SessionMemory, before.SessionMemory) ||
				!apiequality.Semantic.DeepEqual(got.SessionTmp, before.SessionTmp) || !apiequality.Semantic.DeepEqual(got.HomeHeadroom, before.HomeHeadroom) {
				t.Fatalf("concurrent heartbeat mixed evidence: %+v, memory %+v, HOME %+v", got, got.SessionMemory, got.HomeHeadroom)
			}
		})
	}
}

func TestHeartbeatResourceReadingClockSkew(t *testing.T) {
	f := newFixture(t)
	const name = "reading-skew"
	token := f.sessionPod(name, "full", 0)
	path := protocol.HeartbeatPath(name)
	send := func(offset time.Duration) *v1alpha1.AgentStatus {
		t.Helper()
		beat := status(name)
		beat.SessionMemory, beat.HomeHeadroom = fixtureResourceReadings(f.now.Add(offset))
		w := f.do(http.MethodPost, path, token, beat)
		got := f.session(name).Status.Agent
		if w.Code != http.StatusOK || got == nil || got.LastHeartbeat == nil || !got.LastHeartbeat.Time.Equal(f.now) {
			t.Fatalf("clock skew blocked liveness: %d %s", w.Code, w.Body.String())
		}
		return got
	}
	got := send(sessionAllowanceSkew - time.Millisecond)
	if got.SessionMemory == nil || !got.SessionMemory.ObservedAt.Time.Equal(f.now) ||
		got.HomeHeadroom == nil || !got.HomeHeadroom.ObservedAt.Time.Equal(f.now) {
		t.Fatalf("readings were not clamped to receipt: %s", mustJSON(t, got))
	}
	got = send(sessionAllowanceSkew + time.Millisecond)
	if got.SessionMemory != nil || got.HomeHeadroom != nil {
		t.Fatalf("future readings beyond the allowance were stored: %s", mustJSON(t, got))
	}
}
