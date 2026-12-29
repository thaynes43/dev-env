package agentd

import (
	"errors"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

var errCodexCoordinatorRequired = errors.New("coordinator intent or host identity did not match")

// This metadata checks the supported exec route only. A workbench process can
// forge its environment; construction and API authorization remain the trust root.
func codexCoordinatorEntry(s Settings, sess protocol.Session, req CodexThreadRequest) error {
	if (req.ExpectedSessionUID == "") != (req.ExpectedPodUID == "") {
		return errCodexCoordinatorRequired
	}
	if err := codexThreadTarget(s, sess, req.Coordinator, req.Host, req.ExpectedSessionUID, req.ExpectedPodUID); err != nil {
		return err
	}
	if req.Coordinator {
		return protocol.CoordinatorModelEffort(req.Model, req.Effort)
	}
	return nil
}

func codexThreadTarget(s Settings, sess protocol.Session, coordinator bool, host, sessionUID, podUID string) error {
	if (host != "" && host != sess.Name) || (sessionUID != "" && sessionUID != sess.SessionUID) ||
		(podUID != "" && (sessionUID == "" || podUID != s.PodUID)) {
		return errCodexCoordinatorRequired
	}
	privileged := s.WorkbenchPod || s.CodexCoordinatorHost != "" || s.CodexCoordinatorUID != ""
	if !privileged && !coordinator {
		return nil
	}
	if coordinator && s.WorkbenchPod &&
		s.CodexCoordinatorHost == sess.Name && s.CodexCoordinatorUID != "" && s.CodexCoordinatorUID == sess.SessionUID &&
		host == sess.Name && sessionUID == sess.SessionUID && podUID != "" && podUID == s.PodUID {
		return nil
	}
	return errCodexCoordinatorRequired
}
