package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// CodexRemoteStopCapability records a verified recovery-capable agent
// bound to its exact pod, node, original HOME and pullable agent image.
// +kubebuilder:validation:XValidation:rule="self.podUID != oldSelf.podUID || self == oldSelf",message="Codex stop capability is immutable for this pod"
// +kubebuilder:validation:XValidation:rule="self.sessionUID == oldSelf.sessionUID && self.homeClaimName == oldSelf.homeClaimName && self.homeClaimUID == oldSelf.homeClaimUID",message="Codex stop capability replacement must keep the same Session and HOME"
type CodexRemoteStopCapability struct {
	// +kubebuilder:validation:Enum=1
	Version int `json:"version"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	SessionUID string `json:"sessionUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	PodUID string `json:"podUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	HomeClaimName string `json:"homeClaimName"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	HomeClaimUID string `json:"homeClaimUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	NodeName string `json:"nodeName"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	NodeUID string `json:"nodeUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[!-~]+$`
	AgentVersion string `json:"agentVersion"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	ImageID string `json:"imageID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^(([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?([.][A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*|\[[a-fA-F0-9:]+\])(:[0-9]+)?/)?[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*(/[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*)*@sha256:[a-f0-9]{64}$`
	ImageDigest string `json:"imageDigest"`

	// +kubebuilder:validation:Minimum=0
	ContainerRestartCount int32 `json:"containerRestartCount"`

	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:MaxLength=64
	VerifiedAt metav1.Time `json:"verifiedAt"`
}

// CodexRemoteStopPhase is the durable phase of a refused-stop recovery.
type CodexRemoteStopPhase string

const (
	CodexRemoteStopPending          CodexRemoteStopPhase = "StopPending"
	CodexRemoteStopRemovalCommitted CodexRemoteStopPhase = "RemovalCommitted"
	CodexRemoteStopRecoveryRequired CodexRemoteStopPhase = "RecoveryRequired"
	CodexRemoteStopRecoveryHold     CodexRemoteStopPhase = "RecoveryHold"
	CodexRemoteStopComplete         CodexRemoteStopPhase = "Complete"
)

// CodexRemoteStopPodRole identifies the original stop target.
type CodexRemoteStopPodRole string

const (
	CodexRemoteStopExecutor CodexRemoteStopPodRole = "Executor"
	CodexRemoteStopHold     CodexRemoteStopPodRole = "Hold"
)

// CodexRemoteStopStatus records one operation on an original HOME.
// The controller must confirm live bindings and authorize every lifecycle action
// independently of schema validation.
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || (self.sessionUID == oldSelf.sessionUID && self.podUID == oldSelf.podUID && self.podRole == oldSelf.podRole && self.homeClaimName == oldSelf.homeClaimName && self.homeClaimUID == oldSelf.homeClaimUID && self.nodeName == oldSelf.nodeName && self.nodeUID == oldSelf.nodeUID && self.recoveryImageDigest == oldSelf.recoveryImageDigest && self.startedAt == oldSelf.startedAt)",message="Codex stop source binding is immutable"
// +kubebuilder:validation:XValidation:rule="self.operationID == oldSelf.operationID || (oldSelf.phase == 'Complete' && self.phase == 'StopPending' && self.sessionUID == oldSelf.sessionUID && self.homeClaimName == oldSelf.homeClaimName && self.homeClaimUID == oldSelf.homeClaimUID && self.podUID != oldSelf.podUID)",message="a new Codex stop requires Complete, the same HOME and Session, and a different pod"
// +kubebuilder:validation:XValidation:rule="self.operationID == oldSelf.operationID || !(has(self.terminated) || has(self.recoveryAck) || has(self.recoveryHoldUID) || has(self.recoveryHoldNodeName) || has(self.recoveryHoldNodeUID) || has(self.recoveryHoldRescueAttempted) || has(self.recoveryHoldAck) || has(self.recoveryHoldTerminated) || has(self.recoveryHoldRemovalPending))",message="a new Codex stop cannot carry previous recovery evidence"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || self.lastAttemptAt >= oldSelf.lastAttemptAt",message="Codex stop lastAttemptAt cannot move backwards"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || oldSelf.phase != 'Complete' || self == oldSelf",message="completed Codex stop evidence is immutable"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || oldSelf.phase != 'RemovalCommitted' || self.phase == 'RecoveryRequired' || (self.phase in ['RemovalCommitted', 'Complete'] && self.receipt == oldSelf.receipt && self.rescue == oldSelf.rescue && self.removalCommittedAt == oldSelf.removalCommittedAt)",message="committed Codex stop removal evidence cannot change"
// +kubebuilder:validation:XValidation:rule="oldSelf.phase != 'RecoveryRequired' || self.phase in ['RecoveryRequired', 'RecoveryHold']",message="Codex stop RecoveryRequired may only stay in recovery or enter RecoveryHold"
// +kubebuilder:validation:XValidation:rule="oldSelf.phase != 'RecoveryHold' || self.phase in ['RecoveryHold', 'RecoveryRequired', 'RemovalCommitted']",message="Codex stop RecoveryHold may only stay in recovery or commit removal"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || self.phase != 'Complete' || oldSelf.phase in ['RemovalCommitted', 'Complete']",message="Codex stop Complete requires a prior removal decision"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || !has(oldSelf.recoveryHoldUID) || (has(self.recoveryHoldUID) && self.recoveryHoldUID == oldSelf.recoveryHoldUID) || (oldSelf.phase in ['RecoveryHold', 'RecoveryRequired'] && self.phase == 'RecoveryHold' && has(self.recoveryHoldRescueAttempted) && !self.recoveryHoldRescueAttempted && ((has(oldSelf.recoveryHoldRescueAttempted) && !oldSelf.recoveryHoldRescueAttempted) || has(oldSelf.recoveryHoldAck) || has(oldSelf.recoveryHoldTerminated)))",message="replacing a Codex recovery hold requires prior exit evidence or explicit non-admission"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || !has(oldSelf.recoveryHoldUID) || !has(self.recoveryHoldUID) || self.recoveryHoldUID != oldSelf.recoveryHoldUID || ((!has(oldSelf.recoveryHoldNodeName) || (has(self.recoveryHoldNodeName) && self.recoveryHoldNodeName == oldSelf.recoveryHoldNodeName)) && (!has(oldSelf.recoveryHoldNodeUID) || (has(self.recoveryHoldNodeUID) && self.recoveryHoldNodeUID == oldSelf.recoveryHoldNodeUID)))",message="Codex recovery hold node binding is immutable for this pod"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || !has(oldSelf.recoveryHoldUID) || !has(self.recoveryHoldUID) || self.recoveryHoldUID != oldSelf.recoveryHoldUID || !has(oldSelf.recoveryHoldRescueAttempted) || !oldSelf.recoveryHoldRescueAttempted || (has(self.recoveryHoldRescueAttempted) && self.recoveryHoldRescueAttempted)",message="Codex recovery hold rescue admission cannot be undone for this pod"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || !has(oldSelf.recoveryHoldTerminated) || !has(self.recoveryHoldUID) || self.recoveryHoldUID != oldSelf.recoveryHoldUID || (has(self.recoveryHoldTerminated) && self.recoveryHoldTerminated == oldSelf.recoveryHoldTerminated)",message="Codex recovery hold termination evidence must be retained for this pod"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || !has(oldSelf.recoveryHoldAck) || !has(self.recoveryHoldUID) || self.recoveryHoldUID != oldSelf.recoveryHoldUID || (has(self.recoveryHoldAck) && self.recoveryHoldAck == oldSelf.recoveryHoldAck)",message="Codex recovery hold acknowledgement must be retained for this pod"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || !has(oldSelf.terminated) || (has(self.terminated) && self.terminated == oldSelf.terminated)",message="original Codex stop termination evidence must be retained"
// +kubebuilder:validation:XValidation:rule="self.operationID != oldSelf.operationID || !has(oldSelf.recoveryAck) || (has(self.recoveryAck) && self.recoveryAck == oldSelf.recoveryAck)",message="original Codex stop acknowledgement must be retained"
// +kubebuilder:validation:XValidation:rule="self.phase in ['RemovalCommitted', 'Complete'] ? (has(self.receipt) && has(self.rescue) && has(self.removalCommittedAt)) : (!has(self.receipt) && !has(self.rescue) && !has(self.removalCommittedAt))",message="Codex stop removal evidence requires a complete removal decision"
// +kubebuilder:validation:XValidation:rule="!has(self.receipt) || (self.receipt.operationID == self.operationID && self.receipt.sessionUID == self.sessionUID && (self.receipt.podUID == self.podUID || (has(self.recoveryHoldUID) && self.receipt.podUID == self.recoveryHoldUID)))",message="Codex stop receipt must match the operation and its target"
// +kubebuilder:validation:XValidation:rule="!has(self.rescue) || (has(self.receipt) && self.rescue.podUID == self.receipt.podUID)",message="Codex stop rescue must match the receipt pod"
// +kubebuilder:validation:XValidation:rule="!(self.phase in ['RemovalCommitted', 'Complete']) || !((has(self.terminated) || has(self.recoveryAck)) || has(self.recoveryHoldUID)) || (has(self.receipt) && (has(self.recoveryHoldUID) && self.receipt.podUID == self.recoveryHoldUID) && has(self.rescue) && self.rescue.result in ['Verified', 'CleanAndPushed'] && (has(self.terminated) || has(self.recoveryAck)) && has(self.recoveryHoldRescueAttempted) && self.recoveryHoldRescueAttempted)",message="Codex stop recovery requires a successful rescue in the recovery hold"
// +kubebuilder:validation:XValidation:rule="self.phase != 'RecoveryHold' || ((has(self.terminated) || has(self.recoveryAck)) && has(self.recoveryHoldRescueAttempted))",message="Codex stop RecoveryHold requires source exit evidence and an explicit rescue admission decision"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryHoldUID) || self.recoveryHoldUID != self.podUID",message="Codex stop recovery hold must differ from the original pod"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryHoldRescueAttempted) || !self.recoveryHoldRescueAttempted || (has(self.recoveryHoldUID) && has(self.recoveryHoldNodeUID) && has(self.recoveryHoldNodeName))",message="Codex stop recovery hold rescue requires the hold pod and node bindings"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryHoldRemovalPending) || (self.phase == 'RecoveryHold' && has(self.recoveryHoldUID) && has(self.recoveryHoldNodeUID) && has(self.recoveryHoldNodeName) && has(self.recoveryHoldRescueAttempted) && !self.recoveryHoldRescueAttempted && !has(self.recoveryHoldTerminated) && !has(self.recoveryHoldAck))",message="ordinary Codex recovery hold removal requires an exact hold with explicit non-admission"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.recoveryHoldRemovalPending) || self.operationID != oldSelf.operationID || !has(self.recoveryHoldUID) || self.recoveryHoldUID != oldSelf.recoveryHoldUID || has(self.recoveryHoldRemovalPending)",message="Codex recovery hold removal must stay recorded for the bound pod"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryHoldRemovalPending) || (has(oldSelf.recoveryHoldUID) && self.recoveryHoldUID == oldSelf.recoveryHoldUID)",message="Codex recovery hold removal requires a previously bound pod"
// +kubebuilder:validation:XValidation:rule="!has(self.terminated) || (self.terminated.podUID == self.podUID && self.terminated.nodeUID == self.nodeUID)",message="Codex stop termination evidence must match the original pod and node"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryHoldTerminated) || (has(self.recoveryHoldUID) && has(self.recoveryHoldNodeUID) && self.recoveryHoldTerminated.podUID == self.recoveryHoldUID && self.recoveryHoldTerminated.nodeUID == self.recoveryHoldNodeUID)",message="Codex stop hold termination evidence must match the recovery hold pod and node"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryAck) || (self.recoveryAck.podUID == self.podUID && self.recoveryAck.nodeUID == self.nodeUID)",message="Codex stop acknowledgement must match the original pod and node"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryHoldAck) || (has(self.recoveryHoldUID) && has(self.recoveryHoldNodeUID) && self.recoveryHoldAck.podUID == self.recoveryHoldUID && self.recoveryHoldAck.nodeUID == self.recoveryHoldNodeUID)",message="Codex stop hold acknowledgement must match the recovery hold pod and node"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryAck) || (self.recoveryAck.operationID == self.operationID && self.recoveryAck.sessionUID == self.sessionUID && self.recoveryAck.homeClaimUID == self.homeClaimUID)",message="Codex stop acknowledgement must match the operation, Session and HOME"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryHoldAck) || (self.recoveryHoldAck.operationID == self.operationID && self.recoveryHoldAck.sessionUID == self.sessionUID && self.recoveryHoldAck.homeClaimUID == self.homeClaimUID)",message="Codex stop hold acknowledgement must match the operation, Session and HOME"
type CodexRemoteStopStatus struct {
	// +kubebuilder:validation:Enum=1
	Version int `json:"version"`

	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`
	OperationID string `json:"operationID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	SessionUID string `json:"sessionUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	PodUID string `json:"podUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	HomeClaimName string `json:"homeClaimName"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	HomeClaimUID string `json:"homeClaimUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	NodeName string `json:"nodeName"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	NodeUID string `json:"nodeUID"`

	// +kubebuilder:validation:MaxLength=8
	// +kubebuilder:validation:Enum=Executor;Hold
	PodRole CodexRemoteStopPodRole `json:"podRole"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^(([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?([.][A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*|\[[a-fA-F0-9:]+\])(:[0-9]+)?/)?[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*(/[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*)*@sha256:[a-f0-9]{64}$`
	RecoveryImageDigest string `json:"recoveryImageDigest"`

	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:MaxLength=64
	StartedAt metav1.Time `json:"startedAt"`

	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:MaxLength=64
	LastAttemptAt metav1.Time `json:"lastAttemptAt"`

	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Enum=StopPending;RemovalCommitted;RecoveryRequired;RecoveryHold;Complete
	Phase CodexRemoteStopPhase `json:"phase"`

	// +optional
	Receipt *CodexRemoteStopReceipt `json:"receipt,omitempty"`

	// +optional
	Rescue *CodexRemoteStopRescue `json:"rescue,omitempty"`

	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:MaxLength=64
	RemovalCommittedAt *metav1.Time `json:"removalCommittedAt,omitempty"`

	// +optional
	Terminated *CodexRemoteStopTermination `json:"terminated,omitempty"`

	// +optional
	RecoveryHoldTerminated *CodexRemoteStopTermination `json:"recoveryHoldTerminated,omitempty"`

	// +optional
	RecoveryAck *CodexRemoteStopAck `json:"recoveryAck,omitempty"`

	// +optional
	RecoveryHoldRescueAttempted *bool `json:"recoveryHoldRescueAttempted,omitempty"`

	// RecoveryHoldRemovalPending orders ordinary deletion against writer
	// admission for this exact, explicitly unadmitted hold. It does not
	// establish writer exit or a rescue verdict.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self",message="a recovery hold removal decision must be true"
	RecoveryHoldRemovalPending bool `json:"recoveryHoldRemovalPending,omitempty"`

	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	RecoveryHoldUID string `json:"recoveryHoldUID,omitempty"`

	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	RecoveryHoldNodeName string `json:"recoveryHoldNodeName,omitempty"`

	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	RecoveryHoldNodeUID string `json:"recoveryHoldNodeUID,omitempty"`

	// +optional
	RecoveryHoldAck *CodexRemoteStopAck `json:"recoveryHoldAck,omitempty"`
}

// CodexRemoteStopReceipt is the agent's report that it completed
// the stop for one operation, Session and pod.
type CodexRemoteStopReceipt struct {
	// +kubebuilder:validation:Enum=1
	Version int `json:"version"`

	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`
	OperationID string `json:"operationID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	SessionUID string `json:"sessionUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	PodUID string `json:"podUID"`
}

// CodexRemoteStopRescue references a completed status.rescue.
type CodexRemoteStopRescue struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	PodUID string `json:"podUID"`

	// +kubebuilder:validation:Minimum=1
	Generation int64 `json:"generation"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Stamp string `json:"stamp"`

	// +kubebuilder:validation:MaxLength=14
	// +kubebuilder:validation:Enum=Verified;CleanAndPushed;Failed
	Result string `json:"result"`
}

// CodexRemoteStopTermination is the controller's bounded record
// of positive kubelet termination evidence for a bound pod.
type CodexRemoteStopTermination struct {
	// +kubebuilder:validation:Enum=1
	Version int `json:"version"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	PodUID string `json:"podUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	NodeUID string `json:"nodeUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	PodResourceVersion string `json:"podResourceVersion"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	NodeResourceVersion string `json:"nodeResourceVersion"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	LeaseResourceVersion string `json:"leaseResourceVersion"`

	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:MaxLength=64
	LeaseRenewedAt metav1.Time `json:"leaseRenewedAt"`

	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:MaxLength=64
	ObservedAt metav1.Time `json:"observedAt"`

	// +kubebuilder:validation:XValidation:rule="self",message="nodeReady must be true"
	NodeReady bool `json:"nodeReady"`

	// +kubebuilder:validation:XValidation:rule="self",message="allContainersTerminated must be true"
	AllContainersTerminated bool `json:"allContainersTerminated"`
}

// CodexRemoteStopAck is a human exit assertion bound to one
// incident, operation and pod. The actor field does not confer authority.
type CodexRemoteStopAck struct {
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`
	OperationID string `json:"operationID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	SessionUID string `json:"sessionUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	PodUID string `json:"podUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	HomeClaimUID string `json:"homeClaimUID"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	NodeUID string `json:"nodeUID"`

	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=date-time
	// +kubebuilder:validation:MaxLength=64
	At metav1.Time `json:"at"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Actor string `json:"actor"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	EvidenceRef string `json:"evidenceRef"`

	// +kubebuilder:validation:XValidation:rule="self",message="writerExit must be true"
	WriterExit bool `json:"writerExit"`
}
