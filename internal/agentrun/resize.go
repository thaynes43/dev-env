package agentrun

import (
	"context"
	"net/http"
	"net/url"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (a *app) resize(ctx context.Context, args []string) error {
	cmd := newCommand("resize", outputJSON)
	var req apiv1.ResizeSessionRequest
	cmd.fs.StringVar(&req.Size, "size", "", "")
	cmd.fs.StringVar(&req.Home, "home", "", "")
	pos, err := cmd.parse(a, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || (req.Size == "") == (req.Home == "") {
		return usageError("Resize takes one session name and either --size or --home.")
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
	if result.Name != pos[0] || result.SessionUID == "" || (result.Home == nil) != (req.Home == "") {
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
	a.outf("%s will use size %s on its next resume.\n", result.Name, result.Size)
	return nil
}
