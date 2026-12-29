package protocol

import "time"

const (
	ClaudeLoginStateMaxBytes       = 2 << 10
	ClaudeLoginStateMaxAge         = 5 * time.Minute
	ClaudeLoginStateRefresh        = time.Minute
	ClaudeLoginRejectionWarningAge = 3 * time.Minute
	ClaudeLoginStoppedWarningAge   = 30 * time.Minute

	ClaudeWakeClear           = "clear"
	ClaudeWakeWaitingForLogin = "waiting-for-login"
	ClaudeWakeHeld            = "held"
	ClaudeWakeUncertain       = "uncertain"
)

// ClaudeLoginState contains observations with independent clocks. Omission
// means no usable observation. An explicit clear can end a standing issue.
// +kubebuilder:validation:XValidation:rule="has(self.subagents) || has(self.rejection) || has(self.wake) || has(self.lastHold)",message="at least one login observation is required"
type ClaudeLoginState struct {
	Subagents *ClaudeLoginSubagents `json:"subagents,omitempty"`
	Rejection *ClaudeLoginRejection `json:"rejection,omitempty"`
	Wake      *ClaudeLoginWake      `json:"wake,omitempty"`
	LastHold  *ClaudeLoginHold      `json:"lastHold,omitempty"`
}

// All counts and coverage describe the same bounded scan. No-ID results
// contribute to the no-id kind and the unknown state.
// +kubebuilder:validation:XValidation:rule="self.stopped + self.answered + self.unknownState <= 64 && self.stopped + self.answered + self.unknownState == self.beforeStart + self.interrupted + self.noId + self.unknownKind",message="state and kind counts must describe the same bounded set"
// +kubebuilder:validation:XValidation:rule="self.noId <= self.unknownState && self.rejectedRequests >= self.stopped + self.answered + self.unknownState && self.rejectedRequests <= 32 * (self.stopped + self.answered + self.unknownState)",message="no-id results must be unknown and request counts must fit the record"
// +kubebuilder:validation:XValidation:rule="!has(self.stoppedAfterNewerLoginSince) || (self.stopped > 0 && self.stoppedAfterNewerLoginSince <= self.observedAt)",message="a newer-login stop needs a stopped subagent and a time within the observation"
type ClaudeLoginSubagents struct {
	ObservedAt       ClaudeAuthTimestamp `json:"observedAt"`
	CoverageComplete bool                `json:"coverageComplete"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	Stopped int `json:"stopped"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	Answered int `json:"answered"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	UnknownState int `json:"unknownState"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	BeforeStart int `json:"beforeStart"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	Interrupted int `json:"interrupted"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	NoID int `json:"noId"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	UnknownKind int `json:"unknownKind"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2048
	RejectedRequests int `json:"rejectedRequests"`
	// The earliest evidenced time at which a still-stopped subagent had a
	// newer login available. Absent if that boundary cannot be established.
	StoppedAfterNewerLoginSince ClaudeAuthTimestamp `json:"stoppedAfterNewerLoginSince,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.since) || self.since <= self.observedAt",message="rejection must precede or coincide with the observation"
type ClaudeLoginRejection struct {
	ObservedAt ClaudeAuthTimestamp `json:"observedAt"`
	// Absent when the latest observation finds no standing rejection.
	Since ClaudeAuthTimestamp `json:"since,omitempty"`
}

type ClaudeLoginWake struct {
	ObservedAt ClaudeAuthTimestamp `json:"observedAt"`
	// +kubebuilder:validation:MaxLength=17
	// +kubebuilder:validation:Enum=clear;waiting-for-login;held;uncertain
	State string `json:"state"`
}

type ClaudeLoginHold struct {
	ObservedAt ClaudeAuthTimestamp `json:"observedAt"`
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Enum=released-after-write;reached-limit;clock-unavailable;superseded;claim-unavailable;claim-lost;claim-save-failed;interrupted-by-restart;window-passed;hooks-disabled;boot-unavailable;changed-before-publication;window-ended-before-publication;publication-failed
	Outcome string `json:"outcome"`
}

func (at ClaudeAuthTimestamp) Time() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, string(at))
	return t
}

func ClaudeLoginObservationFresh(now time.Time, at ClaudeAuthTimestamp) bool {
	t := at.Time()
	return !t.IsZero() && !t.After(now) && now.Sub(t) < ClaudeLoginStateMaxAge
}

func (s *ClaudeLoginState) Valid() bool {
	return s != nil && (s.Subagents != nil || s.Rejection != nil || s.Wake != nil || s.LastHold != nil) &&
		(s.Subagents == nil || s.Subagents.valid()) &&
		(s.Rejection == nil || s.Rejection.valid()) &&
		(s.Wake == nil || s.Wake.valid()) &&
		(s.LastHold == nil || s.LastHold.valid())
}

func (s ClaudeLoginSubagents) valid() bool {
	for _, count := range []int{s.Stopped, s.Answered, s.UnknownState, s.BeforeStart, s.Interrupted, s.NoID, s.UnknownKind} {
		if count < 0 || count > 64 {
			return false
		}
	}
	total := s.Stopped + s.Answered + s.UnknownState
	return s.ObservedAt.valid() && total <= 64 && total == s.BeforeStart+s.Interrupted+s.NoID+s.UnknownKind &&
		s.NoID <= s.UnknownState && s.RejectedRequests >= total && s.RejectedRequests <= total*32 &&
		(s.StoppedAfterNewerLoginSince == "" || (s.Stopped > 0 && loginTimeAtOrBefore(s.StoppedAfterNewerLoginSince, s.ObservedAt)))
}

func (r ClaudeLoginRejection) valid() bool {
	return r.ObservedAt.valid() && (r.Since == "" || loginTimeAtOrBefore(r.Since, r.ObservedAt))
}

func loginTimeAtOrBefore(at, observedAt ClaudeAuthTimestamp) bool {
	return at.valid() && !at.Time().After(observedAt.Time())
}

func (w ClaudeLoginWake) valid() bool {
	switch w.State {
	case ClaudeWakeClear, ClaudeWakeWaitingForLogin, ClaudeWakeHeld, ClaudeWakeUncertain:
		return w.ObservedAt.valid()
	}
	return false
}

func (h ClaudeLoginHold) valid() bool {
	switch h.Outcome {
	case "released-after-write", "reached-limit", "clock-unavailable", "superseded", "claim-unavailable",
		"claim-lost", "claim-save-failed", "interrupted-by-restart", "window-passed", "hooks-disabled",
		"boot-unavailable", "changed-before-publication", "window-ended-before-publication", "publication-failed":
		return h.ObservedAt.valid()
	}
	return false
}

func (s *ClaudeLoginState) DeepCopy() *ClaudeLoginState {
	if s == nil {
		return nil
	}
	out := *s
	if s.Subagents != nil {
		v := *s.Subagents
		out.Subagents = &v
	}
	if s.Rejection != nil {
		v := *s.Rejection
		out.Rejection = &v
	}
	if s.Wake != nil {
		v := *s.Wake
		out.Wake = &v
	}
	if s.LastHold != nil {
		v := *s.LastHold
		out.LastHold = &v
	}
	return &out
}
