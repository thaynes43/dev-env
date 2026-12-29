# Recover a confined session's Git work

A confined agent, hold or rescue pod sees only its own directory on
`dev-env-duet-rescue`. The operator rejects `agent-run rescue restore` for
a confined source. An authorized operator can recover a bundle through the
shelf while the session's rescue is retained.

1. Confirm the target session's pod has gone. If the Session still exists,
   suspend it and wait for a successful rescue and suspension. Recover the
   bundle before reaping the Session when possible.
2. Find the rescue with `agent-run rescue list --session <session>`. The
   unfiltered list covers the ordinary claim. In the shelf, run
   `agentd ctl hold-rescue --confined <session>/<stamp>` to read the manifest
   and `agentd ctl rescue-verify --confined --id <session>/<stamp>` to check the
   files it names. Continue with a complete, verified rescue.
3. Use an authorized shelf exec to stream the chosen regular `.bundle` file
   under `$AGENTD_CONFINED_RESCUE_DIR/rescue/<session>/<stamp>/` to a private
   local directory. Check its size and SHA-256 against the manifest from
   step 2. Use the exact file name from the manifest. Keep the copy private.
4. From a local clone of the same repository, verify the bundle and fetch
   its refs. Review the refs and recover the files you need.

   ```sh
   git bundle verify /path/to/private-recovery/demo.bundle
   git fetch /path/to/private-recovery/demo.bundle 'refs/*:refs/rescued/*'
   git for-each-ref refs/rescued/
   ```

A rescue with an incomplete or missing bundle needs the original session's
HOME. Keep the HOME when a rescue fails. A shelf read does not extend the
confined retention period.

The confined prune counts from the first shelf record of the Session's
absence. It checks Sessions and running pods again before removal. It can
take multiple runs to clear a large directory. Ordinary rescue retention still counts
from the rescue's own dates.

The shelf needs a fixed-size ReadWriteMany claim named `dev-env-duet-rescue`
in the session namespace. Mount it read-write at `/var/lib/dev-env/duet-rescue`
and set `AGENTD_CONFINED_RESCUE_DIR` to that path. Roll out the compatible
operator and shelf images with confined admission disabled. Create the
claim before applying the shelf mount and setting. Enable confined
admission after the shelf can see the claim. Confined creates and resumes
require the mount. This applies before the first confined start under
DESIGN-081.
