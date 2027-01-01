package apiserver

import (
	"encoding/json"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const sessionReadingMaxAge = 3 * time.Minute

func freshSessionReading(at, now time.Time) bool {
	return !at.IsZero() && !at.After(now.Add(sessionAllowanceSkew)) && now.Sub(at) <= sessionReadingMaxAge
}

// reportedSessionReadingTime uses the same clock-skew budget as allowance
// readings. The observer can be on a different node from agentd or the writer.
func reportedSessionReadingTime(at, now time.Time) metav1.MicroTime {
	if at.After(now) {
		at = now
	}
	return metav1.NewMicroTime(at)
}

func heartbeatSessionMemory(raw json.RawMessage, now time.Time) *v1alpha1.SessionMemoryStatus {
	var reading struct {
		CurrentBytes *int64    `json:"currentBytes"`
		LimitBytes   int64     `json:"limitBytes"`
		ObservedAt   time.Time `json:"observedAt"`
	}
	const limit = v1alpha1.MaxSessionResourceReading
	if json.Unmarshal(raw, &reading) != nil || reading.CurrentBytes == nil ||
		*reading.CurrentBytes < 0 || *reading.CurrentBytes > limit ||
		reading.LimitBytes <= 0 || reading.LimitBytes > limit || !freshSessionReading(reading.ObservedAt, now) {
		return nil
	}
	return &v1alpha1.SessionMemoryStatus{
		CurrentBytes: *reading.CurrentBytes, LimitBytes: reading.LimitBytes, ObservedAt: reportedSessionReadingTime(reading.ObservedAt, now),
	}
}

func heartbeatSessionTmp(raw json.RawMessage, now time.Time) *v1alpha1.SessionTmpStatus {
	var reading struct {
		UsedBytes  *int64    `json:"usedBytes"`
		LimitBytes int64     `json:"limitBytes"`
		Complete   *bool     `json:"complete"`
		ObservedAt time.Time `json:"observedAt"`
	}
	if json.Unmarshal(raw, &reading) != nil || reading.UsedBytes == nil || reading.Complete == nil {
		return nil
	}
	out := v1alpha1.SessionTmpStatus{
		UsedBytes: *reading.UsedBytes, LimitBytes: reading.LimitBytes, Complete: *reading.Complete,
		ObservedAt: metav1.NewMicroTime(reading.ObservedAt),
	}
	if !out.Fresh(now) {
		return nil
	}
	out.ObservedAt = reportedSessionReadingTime(reading.ObservedAt, now)
	return &out
}

func heartbeatHomeHeadroom(raw json.RawMessage, now time.Time) *v1alpha1.HomeHeadroomStatus {
	// The regular protocol decoder accepts an omitted number as zero. Require
	// explicit availability here since a real zero means the filesystem is full.
	type figure struct {
		Available *int64 `json:"available"`
	}
	var required struct {
		Bytes  *figure `json:"bytes"`
		Inodes *figure `json:"inodes"`
	}
	var reading protocol.HomeHeadroom
	if json.Unmarshal(raw, &reading) != nil || !reading.Valid() || !freshSessionReading(reading.ObservedAt, now) ||
		json.Unmarshal(raw, &required) != nil {
		return nil
	}
	bounded := func(in *protocol.HeadroomFigure, fields *figure) *v1alpha1.HomeHeadroomFigure {
		if in == nil || fields == nil || fields.Available == nil || in.Total > v1alpha1.MaxSessionResourceReading {
			return nil
		}
		return &v1alpha1.HomeHeadroomFigure{Total: int64(in.Total), Available: *fields.Available}
	}
	bytes := bounded(reading.Bytes, required.Bytes)
	inodes := bounded(reading.Inodes, required.Inodes)
	if bytes == nil && inodes == nil {
		return nil
	}
	return &v1alpha1.HomeHeadroomStatus{ObservedAt: reportedSessionReadingTime(reading.ObservedAt, now), Bytes: bytes, Inodes: inodes}
}

// withHeartbeatReadings writes every member of each sample, including nulls
// for absent dimensions. MergeFrom alone can omit members equal to the base
// and splice together values from concurrent heartbeats. The reporting PodUID
// is written with the samples, so a patch cannot attach another pod's evidence.
func withHeartbeatReadings(sess *v1alpha1.AgentSession, patch client.Patch) (client.Patch, error) {
	raw, err := patch.Data(sess)
	if err != nil {
		return nil, err
	}
	var diff map[string]json.RawMessage
	if err := json.Unmarshal(raw, &diff); err != nil {
		return nil, err
	}
	type fields map[string]json.RawMessage
	var status, agent fields
	if err := json.Unmarshal(diff["status"], &status); len(diff["status"]) != 0 && err != nil {
		return nil, err
	}
	if err := json.Unmarshal(status["agent"], &agent); len(status["agent"]) != 0 && err != nil {
		return nil, err
	}
	if status == nil {
		status = make(fields)
	}
	if agent == nil {
		agent = make(fields)
	}
	a := sess.Status.Agent
	type homePatch struct {
		ObservedAt metav1.MicroTime             `json:"observedAt"`
		Bytes      *v1alpha1.HomeHeadroomFigure `json:"bytes"`
		Inodes     *v1alpha1.HomeHeadroomFigure `json:"inodes"`
	}
	var home *homePatch
	if h := a.HomeHeadroom; h != nil {
		home = &homePatch{ObservedAt: h.ObservedAt, Bytes: h.Bytes, Inodes: h.Inodes}
	}
	for key, value := range map[string]any{"sessionMemory": a.SessionMemory, "sessionTmp": a.SessionTmp, "homeHeadroom": home} {
		agent[key], err = json.Marshal(value)
		if err != nil {
			return nil, err
		}
	}
	status["agent"], err = json.Marshal(agent)
	if err != nil {
		return nil, err
	}
	diff["status"], err = json.Marshal(status)
	if err != nil {
		return nil, err
	}
	raw, err = json.Marshal(diff)
	return client.RawPatch(types.MergePatchType, raw), err
}
