# Recover a confined session's Git work

A confined pod sees only its own directory on `dev-env-duet-rescue`. The
executor mounts that directory read-only. The operator waits for the executor
pod to go before starting the hold pod, which writes the rescue. The lock
lives in the hold pod's private runtime directory. The hold has no agent to
stop and never reads agent stop state from HOME. Every attempt uses a fresh
stamp and refuses any existing entry at that stamp. The operator rejects `agent-run rescue restore` for
a confined source. An authorized operator can recover a bundle through the
shelf while the session's rescue is retained.

1. Confirm the target session's pod has gone. If the Session still exists,
   suspend it and wait for a successful rescue and suspension. Recover the
   bundle before reaping the Session when possible.
2. Find the rescue with `agent-run rescue list --session <session>`. The
   unfiltered list covers the ordinary claim. In the shelf, run
   `agentd ctl hold-rescue --confined <session>/<stamp>` to read the manifest
   and `agentd ctl rescue-verify --confined --id <session>/<stamp>` to check a
   complete rescue. `"complete": false` marks an incomplete manifest. Read
   `refused` for missing work and `repos` for saved bundles. Check each saved
   file's size and digest before using it.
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

## Clear a kept HOME

A failed rescue keeps the HOME. The operator checks a starting hold pod every
five seconds and removes it if it has not started within 15 minutes of
creation. Its container ends 150 seconds after it starts. The rescue command
has a two-minute limit. The operator removes the pod on failure. When the hold
ends or its exec fails before returning a report, the operator records one
failed attempt. This also covers an interrupted exec after an operator restart.
It retries that failure or a transient fetch failure in a fresh hold pod at most
twice, after 15 and then 30 minutes with the default retry interval. Four
HOMEs held after failed rescue pause new Duet starts.

1. Identify the failed Session and confirm that its executor and any hold
   pod are gone. Use the original claim and check that its owner matches
   the Session UID.
2. Recover the work with the bundle steps above or from the original HOME.
   Confined rescue uses a private Git directory for each repository. It
   verifies and saves the session repository's bundle before rescuing up to
   four extra clones in `~/repos`. The extra clones share the remaining time.
   A clean and pushed session repository gets a full bundle when an extra
   clone needs rescue. If the session repository is blobless, the hold fetches
   historical objects from its trusted origin into the private Git directory.
   The manifest names any extra clone that exceeds its share. It fetches an extra
   clone only when its sole origin is
   `https://github.com/thaynes43/<name>`, with an optional `.git` suffix or
   trailing slash. Full clones with other origins get a self-contained
   bundle with a 256 MiB limit. An offline partial clone is refused because
   it can be missing objects. Ignored directories are skipped unless they
   hold tracked paths. Any refused work keeps the HOME for manual recovery.
3. After correcting the failure, an operator with permission to annotate
   the Session can set
   `dev-env.haynesops.com/confined-rescue-retry-at` to the current UTC
   timestamp in RFC 3339 format. Each timestamp authorizes one attempt.
   Wait for its recorded result before asking for another.
4. After verifying the recovered work, use the normal archive or reap
   process to release the HOME. If the rescue still cannot be verified,
   keep the claim until a person has verified the recovery and cleared it.
