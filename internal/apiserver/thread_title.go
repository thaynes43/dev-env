package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	utilexec "k8s.io/client-go/util/exec"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/podexec"
)

func (s *Server) renameThreadTitle(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	id := r.PathValue("thread")
	if !apiv1.ValidThreadID(id) {
		return 0, nil, invalid(fieldError("thread", "an exact native Codex thread ID"))
	}
	var req apiv1.ThreadTitleRequest
	if err := decodeJSON(w, r, 4<<10, &req, true); err != nil {
		return 0, nil, err
	}
	title, valid := apiv1.NormalizeThreadTitle(req.Title)
	if !valid {
		return 0, nil, invalid(fieldError("title", "%s", apiv1.ThreadTitleRule))
	}
	host, err := s.liveSession(ctx, r, c)
	if err != nil {
		return 0, nil, err
	}
	answer := func(code string) (int, any, error) {
		return http.StatusOK, apiv1.ThreadTitleResult{Host: host.Name, ThreadID: id, Code: code}, nil
	}
	if host.Spec.Agent != v1alpha1.AgentCodex || host.Spec.Mode != v1alpha1.ModeRemote {
		return answer("not_codex_host")
	}
	if host.Status.Phase != v1alpha1.PhaseRunning || host.Spec.OperatingMode == v1alpha1.OperatingModeSuspended || !host.DeletionTimestamp.IsZero() {
		return answer("host_not_running")
	}
	if err := s.checkSessionTaskBudget(ctx, host); err != nil {
		return 0, nil, err
	}
	pod, err := s.runningPod(ctx, host)
	if err != nil {
		return 0, nil, err
	}
	if err := s.admitThreadHost(ctx, c, host, pod, req.Coordinator); err != nil {
		return 0, nil, err
	}
	if !req.Coordinator {
		if err := s.threadProfileFence(ctx, c, host, pod); err != nil {
			return 0, nil, err
		}
	}
	if s.Exec == nil {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "this API cannot exec into pods")
	}
	if host.UID == "" || pod.UID == "" {
		return answer("thread_target_changed")
	}
	ctx, cancel := context.WithTimeout(ctx, podCmdTimeout)
	defer cancel()
	argv := []string{podexec.AgentdPath, "ctl", "thread-title", "--host", host.Name, "--thread", id, "--title", title,
		"--expected-session-uid", string(host.UID), "--expected-pod-uid", string(pod.UID)}
	if req.Coordinator {
		argv = append(argv, "--coordinator")
	}
	stdout, stderr := &limitedBuffer{max: 4 << 10}, &limitedBuffer{max: 4 << 10}
	err = s.Exec.Run(ctx, pod.Namespace, pod.Name, controller.ContainerName, argv, strings.NewReader(""), stdout, stderr)
	exitCode := 0
	var exit utilexec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		exitCode = exit.ExitStatus()
	default:
		return answer("title_unconfirmed")
	}
	if exitCode == exitCtlUsage && strings.TrimSpace(stdout.String()) == "" && strings.Contains(stderr.String(), "usage: ctl") {
		return answer("route_unsupported")
	}
	var result apiv1.ThreadTitleResult
	if json.Unmarshal([]byte(stdout.String()), &result) != nil || !result.Matches(host.Name, id, title) || result.Exit() != exitCode {
		return answer("title_unconfirmed")
	}
	return http.StatusOK, result, nil
}
