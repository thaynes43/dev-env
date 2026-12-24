package agentrun

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (a *app) resize(ctx context.Context, args []string) error {
	cmd := newCommand("resize", outputJSON)
	var req apiv1.ResizeSessionRequest
	nonemptyFlag(cmd.fs, "size", &req.Size)
	choices := resourceChoiceFlags(cmd.fs)
	pos, err := cmd.parse(a, args)
	if err != nil {
		return err
	}
	req.Home = choices.Home
	if choices.CPU != "" || choices.Memory != "" || choices.Tmp != "" {
		req.Resources = &apiv1.ComputeResourceChoices{CPU: choices.CPU, Memory: choices.Memory, Tmp: choices.Tmp}
	}
	if len(pos) != 1 || req.OperationCount() != 1 {
		return usageError("Resize takes one session name and one operation: --size, --home, or any combination of --cpu, --memory and --tmp.")
	}
	if req.Size != "" && req.Size != "S" && req.Size != "M" && req.Size != "L" {
		return usageError("Use S, M or L with --size.")
	}
	c, err := a.connect(ctx, cmd.c.conn)
	if err != nil {
		return err
	}
	var result apiv1.ResizeSessionResult
	path := apiv1.SessionResizePath(url.PathEscape(pos[0]))
	_, err = a.callOnce(ctx, c, http.MethodPost, path, req, &result)
	if err != nil {
		return err
	}
	if result.Name != pos[0] || result.SessionUID == "" || (result.Home == nil) != (req.Home == "") ||
		!matchesResizeResources(req.Resources, result.Resources) {
		return unconfirmed(http.MethodPost, path, "the resize receipt did not identify the requested session and operation")
	}
	if cmd.c.output == outputJSON {
		return a.printJSON(result)
	}
	if h := result.Home; h != nil {
		if h.State == "Pending" {
			a.outf("The HOME resize to %s for %s is pending. Check agent-run show %s before resuming.\n", h.Storage, result.Name, result.Name)
		} else {
			a.outf("The HOME claim for %s requests %s.\n", result.Name, h.Storage)
		}
		return nil
	}
	if r := result.Resources; r != nil {
		var limits []string
		if r.CPU != "" {
			limits = append(limits, "CPU "+r.CPU)
		}
		if r.Memory != "" {
			limits = append(limits, "memory "+r.Memory)
		}
		if r.Tmp != "" {
			limits = append(limits, "/tmp "+r.Tmp)
		}
		a.outf("%s will use these limits on its next resume: %s.\n", result.Name, strings.Join(limits, ", "))
		return nil
	}
	a.outf("%s will use size %s on its next resume.\n", result.Name, result.Size)
	return nil
}

func matchesResizeResources(want, got *apiv1.ComputeResourceChoices) bool {
	if want == nil || got == nil {
		return want == got
	}
	for _, field := range [][2]string{{want.CPU, got.CPU}, {want.Memory, got.Memory}, {want.Tmp, got.Tmp}} {
		if field[0] == "" && field[1] == "" {
			continue
		}
		requested, err := resource.ParseQuantity(field[0])
		saved, savedErr := resource.ParseQuantity(field[1])
		if err != nil || savedErr != nil || requested.Cmp(saved) != 0 {
			return false
		}
	}
	return true
}
