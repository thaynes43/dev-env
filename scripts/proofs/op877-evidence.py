#!/usr/bin/env python3
"""Check private OP877 snapshots locally and print only bounded evidence."""

import argparse
import json
import os
import re
import stat
import sys
from pathlib import Path

PREFIX = "dev-env.haynesops.com/"
API_VERSION = "dev-env.haynesops.com/v1alpha1"
STOP_ENV = "AGENTD_CODEX_REMOTE_STOP_SESSION_UID"
UID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}")
IMAGE = re.compile(r"[A-Za-z0-9.:/_-]{1,440}@sha256:[0-9a-f]{64}")
RELEASE = re.compile(r"v?(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)")


class Refused(Exception):
    """A bounded diagnostic with no private input values."""


def require(condition, reason):
    if not condition:
        raise Refused(reason)


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, "duplicate JSON member")
        result[key] = value
    return result


def reject_constant(_token):
    raise Refused("non-JSON numeric constant")


def decode(raw):
    return json.loads(raw, object_pairs_hook=unique_object, parse_constant=reject_constant)


def identity(value):
    require(isinstance(value, str) and UID.fullmatch(value)
            and value != "00000000-0000-0000-0000-000000000000", "invalid object identity")
    return value


def private_json(directory, name, limit=2 << 20):
    fd = os.open(directory / name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(fd)
        require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() and info.st_nlink == 1
                and info.st_mode & 0o077 == 0, "evidence file must be private and regular")
        raw = stream.read(limit + 1)
        require(len(raw) <= limit, "evidence exceeds size bound")
    return decode(raw)


def one(items, key, value):
    found = [entry for entry in items if entry.get(key) == value]
    require(len(found) == 1, "required evidence entry is missing or ambiguous")
    return found[0]


def owner(obj, session):
    ref = one(obj["metadata"]["ownerReferences"], "controller", True)
    return (ref["apiVersion"], ref["kind"], ref["name"], ref["uid"]) == (
        API_VERSION, "AgentSession", session["name"], session["uid"]
    )


def live_triplet(directory, stage):
    sess, pod, home = (private_json(directory, f"{kind}-{stage}.json")
                       for kind in ("session", "pod", "home"))
    require((sess.get("apiVersion"), sess.get("kind"), pod.get("kind"), home.get("kind")) ==
            (API_VERSION, "AgentSession", "Pod", "PersistentVolumeClaim"), "object kind mismatch")
    sm, pm, hm = (obj["metadata"] for obj in (sess, pod, home))
    require(all(not m.get("deletionTimestamp") for m in (sm, pm, hm))
            and sm["namespace"] == pm["namespace"] == hm["namespace"]
            and sm["name"] == pm["name"] and hm["name"] == "home-" + sm["name"]
            and owner(pod, sm) and owner(home, sm), "original Session, pod and HOME ownership required")
    require(pm.get("annotations", {}).get(PREFIX + "codex-stop-home-uid") == hm["uid"]
            and one(pod["spec"]["volumes"], "name", "home")["persistentVolumeClaim"]["claimName"] == hm["name"],
            "pod does not mount the recorded HOME")
    pair = {"sessionUID": identity(sm["uid"]), "podUID": identity(pm["uid"]),
            "homeClaimUID": identity(hm["uid"])}
    return sess, pod, pair


def verify_source(directory, digest):
    session, pod, bound = live_triplet(directory, "before")
    spec = pod["spec"]
    require(session["spec"]["agent"] == "codex" and session["spec"]["mode"] == "remote"
            and not session["spec"].get("workspace") and not session["status"].get("privateHistory")
            and spec["serviceAccountName"] == "dev-env-agent"
            and not spec.get("hostPID") and not spec.get("shareProcessNamespace"),
            "ordinary remote Codex fixture with a dedicated PID namespace required")
    previous = session["status"].get("codexRemoteStop")
    require(previous is None or previous["phase"] == "Complete", "a prior stop is active")
    agent = one(spec["containers"], "name", "agent")
    status = one(pod["status"]["containerStatuses"], "name", "agent")
    env = agent["env"]
    construction = one(env, "name", STOP_ENV)
    inline = one(env, "name", "AGENTD_SESSION")
    selector = one(env, "name", "AGENTD_SESSION_FILE")
    doc = decode(inline["value"])
    require(construction.get("value") == bound["sessionUID"] and selector.get("value", "") == ""
            and all("valueFrom" not in v for v in (construction, inline, selector))
            and doc.get("sessionUID") == bound["sessionUID"] and doc.get("codexStopRecovery") is True
            and doc.get("agent") == "codex" and doc.get("mode") == "remote"
            and not doc.get("workspace") and not doc.get("privateHistoryRetained")
            and agent.get("command", []) in ([], ["/usr/local/bin/tini", "--", "/usr/local/bin/agentd"])
            and agent.get("args", []) in ([], ["run"]),
            "source pod lacks its qualified construction decision")
    node, restarts = spec["nodeName"], status["restartCount"]
    require(isinstance(node, str) and 0 < len(node) <= 253 and type(restarts) is int and restarts >= 0,
            "source pod lacks a node or restart observation")
    image_id = status["imageID"]
    require(agent["image"] == digest and image_id.removeprefix("docker-pullable://") in
            {digest, digest.split("@", 1)[1]}, "source image does not match the qualified digest")
    version = private_json(directory, "agent-version.json", 4096)
    stamp = version["version"]
    require(version["binary"] == "agentd" and type(version["codexStopRecovery"]) is int
            and version["codexStopRecovery"] == 1
            and isinstance(stamp, str) and len(stamp) <= 64 and RELEASE.fullmatch(stamp),
            "agentd answer lacks released stop capability")
    before = private_json(directory, "before.json")
    require(before["uid"] == bound["sessionUID"] and before["name"] == session["metadata"]["name"]
            and before["phase"] == "Running" and not waiting(before)
            and one(before["conditions"], "type", "PodReady")["status"] == "True",
            "source API detail does not show a ready fixture")
    return session, bound, (image_id, node, restarts, stamp)


def operation(directory, session, bound, observed, digest):
    image_id, node, restarts, stamp = observed
    stopping = private_json(directory, "stopping-session.json")
    st = stopping["status"]
    op, capability = st["codexRemoteStop"], st["codexRemoteStopCapability"]
    previous = session["status"].get("codexRemoteStop", {})
    require(stopping["metadata"]["uid"] == bound["sessionUID"]
            and op["phase"] == "StopPending" and op["podRole"] == "Executor"
            and identity(op["operationID"]) != previous.get("operationID")
            and "receipt" not in op and "rescue" not in op, "a fresh interrupted-stop operation is required")
    for record in (op, capability):
        require(type(record["version"]) is int and record["version"] == 1
                and all(record[k] == v for k, v in bound.items())
                and record["homeClaimName"] == "home-" + session["metadata"]["name"],
                "stop record identity mismatch")
    require(op["recoveryImageDigest"] == capability["imageDigest"] == digest
            and capability["imageID"] == image_id and capability["agentVersion"] == stamp
            and capability["nodeName"] == op["nodeName"] == node
            and capability["containerRestartCount"] == restarts
            and capability["nodeUID"] == identity(op["nodeUID"]),
            "confirmed stop capability does not match the source")
    return op


def waiting(view):
    return any(c.get("type") == "CodexStopWaiting" and c.get("status") == "True"
               for c in view.get("conditions", []))


def matches_stop_view(view, op, status, reason):
    marker = one(view["conditions"], "type", "CodexStopWaiting")
    return (marker.get("status"), marker.get("reason"), marker.get("message")) == (
        status, reason, op["operationID"]
    )


def require_waiting(view, bound, op, phase, mode):
    require(view["uid"] == bound["sessionUID"] and view["phase"] == phase
            and view["operatingMode"] == mode and not view.get("reaping")
            and matches_stop_view(view, op, "True", "Active")
            and view["pending"].startswith("Resume is waiting.")
            and one(view["conditions"], "type", "PodReady")["status"] == "False"
            and one(view["conditions"], "type", "RemovalBlocked")["status"] == "True",
            "API did not show the active stop and requested mode")


def pending(directory, bound, op):
    session, _, current = live_triplet(directory, "pending")
    interrupted = private_json(directory, "interrupted.json", 1024)
    require(interrupted.get("result") == "interrupted" and interrupted.get("podUID") == bound["podUID"]
            and interrupted.get("operationID") == op["operationID"]
            and all(type(interrupted.get(key)) is int and 0 <= interrupted[key] < cap * 1_000_000_000
                    for key, cap in (("graceElapsedNS", 30), ("interruptElapsedNS", 20))),
            "interruption evidence is absent or expired")
    active = session["status"]["codexRemoteStop"]
    fields = ("version", "operationID", "sessionUID", "podUID", "homeClaimName", "homeClaimUID",
              "nodeName", "nodeUID", "recoveryImageDigest", "phase", "podRole")
    require(bound == current and all(active[key] == op[key] for key in fields)
            and "receipt" not in active and "rescue" not in active
            and session["spec"]["operatingMode"] == "Running"
            and session["status"]["phase"] == "Pending"
            and one(session["status"]["conditions"], "type", "PodReady")["status"] == "False",
            "persisted pending status or source binding changed")
    require_waiting(private_json(directory, "stopping.json"), bound, op, "Suspended", "Suspended")
    for file in ("resume.json", "pending.json"):
        require_waiting(private_json(directory, file), bound, op, "Pending", "Running")


def complete(directory, bound, op):
    session, _, current = live_triplet(directory, "after")
    require(current["sessionUID"] == bound["sessionUID"] and current["homeClaimUID"] == bound["homeClaimUID"]
            and current["podUID"] != bound["podUID"], "replacement pod or original HOME mismatch")
    stopped = session["status"]["codexRemoteStop"]
    receipt, recorded = stopped["receipt"], stopped["rescue"]
    # The running replacement may have superseded the status rescue. The
    # operation retains its exact rescue reference and timestamp.
    rescue = session["status"]["rescue"]
    require(stopped["phase"] == "Complete" and stopped["operationID"] == op["operationID"]
            and all(stopped[key] == value for key, value in bound.items())
            and receipt == {"version": 1, "operationID": op["operationID"],
                            "sessionUID": bound["sessionUID"], "podUID": bound["podUID"]}
            and recorded["podUID"] == bound["podUID"] and bool(recorded["stamp"])
            and recorded["result"] in {"Verified", "CleanAndPushed"}
            and all(recorded[key] == rescue[key] for key in ("podUID", "generation", "stamp", "result"))
            and stopped["removalCommittedAt"] == rescue["at"], "completion lacks a matching rescue and receipt")
    detail = private_json(directory, "after.json")
    require(detail["uid"] == bound["sessionUID"] and detail["phase"] == "Running"
            and matches_stop_view(detail, op, "False", "Complete")
            and one(detail["conditions"], "type", "PodReady")["status"] == "True",
            "replacement is not ready in API detail")
    return current["podUID"]


class ProofParser(argparse.ArgumentParser):
    def error(self, _message):
        self.exit(2, "invalid evidence checker arguments\n")


def main():
    parser = ProofParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--directory", required=True, type=Path)
    parser.add_argument("--stage", required=True, choices=("before", "operation", "pending", "after"))
    parser.add_argument("--qualified-digest", required=True)
    args = parser.parse_args()
    try:
        directory = args.directory
        info = directory.lstat()
        require(directory.is_absolute() and directory.resolve(strict=True) == directory
                and stat.S_ISDIR(info.st_mode) and info.st_uid == os.geteuid()
                and info.st_mode & 0o077 == 0, "evidence directory must be private")
        digest = args.qualified_digest
        require(IMAGE.fullmatch(digest), "expected one qualified pullable digest")
        session, bound, observed = verify_source(directory, digest)
        result = {**bound, "imageDigest": digest, "version": observed[3]}
        if args.stage != "before":
            op = operation(directory, session, bound, observed, digest)
            if args.stage == "operation":
                print(op["operationID"])
                return 0
            result["operationID"] = op["operationID"]
            pending(directory, bound, op)
            if args.stage == "after":
                result["replacementPodUID"] = complete(directory, bound, op)
        result["snapshotCheck"] = args.stage
        print(json.dumps(result))
    except Refused as err:
        print(str(err), file=sys.stderr)
        return 2
    except (OSError, KeyError, ValueError, TypeError, AttributeError, RecursionError):
        print("proof evidence is unavailable or malformed", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
