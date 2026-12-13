package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
)

const (
	// CodexStopRecoveryProtocol is advertised by agents with the bound stop contract.
	CodexStopRecoveryProtocol = 1
	// MaxCodexStopVersionBytes bounds the protected agentd version probe's stdout.
	MaxCodexStopVersionBytes = 4 << 10
)

var (
	codexStopOperationUUID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
	agentVersionToken      = regexp.MustCompile(`^[!-~]{1,64}$`)
	errCodexStopVersion    = errors.New("invalid agentd stop recovery version answer")
)

// CodexStopVersion is the opt-in version answer. Its stamp is diagnostic;
// the explicit protocol member qualifies development and release builds alike.
type CodexStopVersion struct {
	Binary            string `json:"binary"`
	Version           string `json:"version"`
	CodexStopRecovery int    `json:"codexStopRecovery"`
}

func (v CodexStopVersion) valid() bool {
	return v.Binary == "agentd" && agentVersionToken.MatchString(v.Version) && v.CodexStopRecovery == CodexStopRecoveryProtocol
}

// EncodeCodexStopVersion writes a bounded answer and rejects an invalid build stamp.
func EncodeCodexStopVersion(w io.Writer, version string) error {
	v := CodexStopVersion{Binary: "agentd", Version: version, CodexStopRecovery: CodexStopRecoveryProtocol}
	if !v.valid() {
		return errCodexStopVersion
	}
	return json.NewEncoder(w).Encode(v)
}

// ParseCodexStopVersion accepts one object. Decode members individually so
// duplicate keys and incorrectly cased required keys cannot qualify a probe.
func ParseCodexStopVersion(answer []byte) (CodexStopVersion, error) {
	var v CodexStopVersion
	if len(answer) > MaxCodexStopVersionBytes {
		return v, errCodexStopVersion
	}
	dec := json.NewDecoder(bytes.NewReader(answer))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return v, errCodexStopVersion
	}
	seen := make(map[string]bool)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return CodexStopVersion{}, errCodexStopVersion
		}
		seen[key] = true
		var dst any
		switch key {
		case "binary":
			dst = &v.Binary
		case "version":
			dst = &v.Version
		case "codexStopRecovery":
			dst = &v.CodexStopRecovery
		default:
			dst = new(json.RawMessage)
		}
		if err := dec.Decode(dst); err != nil {
			return CodexStopVersion{}, errCodexStopVersion
		}
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || !v.valid() {
		return CodexStopVersion{}, errCodexStopVersion
	}
	if _, err := dec.Token(); err != io.EOF {
		return CodexStopVersion{}, errCodexStopVersion
	}
	return v, nil
}

// CodexStopBinding identifies one request and its exact exec target. The
// operator obtains these IDs from its confirmed operation, including the hold
// UID when dispatching to a recovery hold.
type CodexStopBinding struct {
	OperationID string
	SessionUID  string
	PodUID      string
}

func (b CodexStopBinding) Valid() bool {
	return codexStopOperationUUID.MatchString(b.OperationID) &&
		len(b.SessionUID) >= 1 && len(b.SessionUID) <= 128 &&
		len(b.PodUID) >= 1 && len(b.PodUID) <= 128
}

// CodexStopReceipt is reported in memory after a completed c1 stop. The
// controller matches it to the operation and exact target before using it.
type CodexStopReceipt struct {
	Version     int    `json:"version"`
	OperationID string `json:"operationID"`
	SessionUID  string `json:"sessionUID"`
	PodUID      string `json:"podUID"`
}

func (b CodexStopBinding) Receipt() CodexStopReceipt {
	return CodexStopReceipt{
		Version: CodexStopRecoveryProtocol, OperationID: b.OperationID,
		SessionUID: b.SessionUID, PodUID: b.PodUID,
	}
}
