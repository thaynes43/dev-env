import copy
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
HELPER = ROOT / "scripts/proofs/op877-evidence.py"
DESIGN = ROOT / ".agents/sagas/distributed-dev-env/designs/068-codex-refused-stop-recovery.md"
API = "dev-env.haynesops.com/v1alpha1"
DIGEST = "example.invalid/dev/agent@sha256:" + "a" * 64
NAME = "disposable-proof-fixture"
SESSION = "11111111-1111-1111-1111-111111111111"
POD = "22222222-2222-2222-2222-222222222222"
OPERATION = "33333333-3333-3333-3333-333333333333"
HOME = "44444444-4444-4444-4444-444444444444"
NODE = "55555555-5555-5555-5555-555555555555"
NEW_POD = "66666666-6666-6666-6666-666666666666"
PRIVATE = "synthetic private statement"


def fixture():
    session_meta = {"name": NAME, "namespace": "dev-agents", "uid": SESSION}
    owner = {"name": NAME, "kind": "AgentSession", "apiVersion": API, "uid": SESSION, "controller": True}
    pod_meta = {"name": NAME, "namespace": "dev-agents", "uid": POD, "ownerReferences": [owner],
                "annotations": {"dev-env.haynesops.com/codex-stop-home-uid": HOME}}
    home_meta = {"name": "home-" + NAME, "namespace": "dev-agents", "uid": HOME, "ownerReferences": [owner]}
    source = {"kind": "AgentSession", "apiVersion": API, "metadata": session_meta,
              "spec": {"agent": "codex", "mode": "remote", "operatingMode": "Running", "prompt": PRIVATE},
              "status": {"phase": "Running", "conditions": [{"type": "PodReady", "status": "True"}]}}
    pod = {"kind": "Pod", "metadata": pod_meta, "spec": {
        "serviceAccountName": "dev-env-agent", "nodeName": "fixture-node",
        "containers": [{"name": "agent", "image": DIGEST, "env": [
            {"name": "AGENTD_CODEX_REMOTE_STOP_SESSION_UID", "value": SESSION},
            {"name": "AGENTD_SESSION_FILE"},
            {"name": "AGENTD_SESSION", "value": json.dumps({
                "sessionUID": SESSION, "codexStopRecovery": True, "agent": "codex", "mode": "remote",
            })},
        ]}],
        "volumes": [{"name": "home", "persistentVolumeClaim": {"claimName": "home-" + NAME}}],
    }, "status": {"containerStatuses": [{"name": "agent", "imageID": DIGEST, "restartCount": 0}]}}
    home = {"kind": "PersistentVolumeClaim", "metadata": home_meta}
    bound = {"version": 1, "sessionUID": SESSION, "podUID": POD, "homeClaimUID": HOME,
             "homeClaimName": "home-" + NAME, "nodeName": "fixture-node", "nodeUID": NODE}
    op = {**bound, "operationID": OPERATION, "phase": "StopPending", "podRole": "Executor",
          "recoveryImageDigest": DIGEST}
    cap = {**bound, "imageDigest": DIGEST, "imageID": DIGEST, "agentVersion": "2.115.0", "containerRestartCount": 0}
    blocked = [{"type": "PodReady", "status": "False"},
               {"type": "RemovalBlocked", "status": "True"}, {"type": "CodexStopWaiting", "status": "True", "reason": "Active", "message": OPERATION}]
    stopping = {**source, "spec": {**source["spec"], "operatingMode": "Suspended"},
                "status": {"phase": "Suspended", "codexRemoteStop": op, "codexRemoteStopCapability": cap}}
    pending = {**source, "status": {**stopping["status"], "phase": "Pending", "conditions": blocked}}
    rescue = {"podUID": POD, "generation": 2, "stamp": "fixture", "result": "Verified"}
    receipt = {"version": 1, "operationID": OPERATION, "sessionUID": SESSION, "podUID": POD}
    done = {**op, "phase": "Complete", "receipt": receipt, "rescue": rescue,
            "removalCommittedAt": "2026-12-13T00:00:00Z"}
    after = {**source, "status": {**source["status"], "codexRemoteStop": done,
                                 "rescue": {**rescue, "at": done["removalCommittedAt"], "superseded": True}}}
    ready_view = {"name": NAME, "uid": SESSION, "phase": "Running", "conditions": source["status"]["conditions"]}
    waiting_view = {"name": NAME, "uid": SESSION, "phase": "Pending", "conditions": blocked,
                    "pending": "Resume is waiting. The test is keeping the original HOME.", "operatingMode": "Running"}
    return {
        "before.json": ready_view, "session-before.json": source, "pod-before.json": pod, "home-before.json": home,
        "agent-version.json": {"binary": "agentd", "version": "2.115.0", "codexStopRecovery": 1},
        "stopping-session.json": stopping,
        "stopping.json": {**waiting_view, "phase": "Suspended", "operatingMode": "Suspended"},
        "suspend.json": {"sessions": [ready_view]},
        "interrupted.json": {"result": "interrupted", "operationID": OPERATION, "podUID": POD,
                             "graceElapsedNS": 2_000_000_000, "interruptElapsedNS": 100_000_000},
        "pending.json": waiting_view, "resume.json": waiting_view,
        "session-pending.json": pending, "pod-pending.json": pod, "home-pending.json": home,
        "after.json": {**ready_view, "conditions": ready_view["conditions"] + [
            {"type": "CodexStopWaiting", "status": "False", "reason": "Complete", "message": OPERATION},
        ]}, "session-after.json": after, "pod-after.json": {
            **pod, "metadata": {**pod_meta, "uid": NEW_POD},
        }, "home-after.json": home,
    }


# Tests expose only fake cluster binaries. The fakes reject commands outside
# the reviewed recipe and replay private JSON files from the temporary fixture.
FAKE_CLI = r"""
import json
import os
import pathlib
import sys

root = pathlib.Path(os.environ["FIXTURE"])
state = pathlib.Path(os.environ["FIXTURE_STATE"])
phase = state.read_text()
snapshot = "pending" if phase == "resume-requested" else phase
args = sys.argv[1:]
name = os.environ["FIXTURE_HOST"]

def emit(file):
    sys.stdout.write((root / file).read_text())

if pathlib.Path(sys.argv[0]).name == "agent-run":
    if args in [["help", c] for c in ("show", "suspend", "resume")]:
        print("fixture usage")
    elif args == ["show", name, "--json", "--once"]:
        emit(snapshot + ".json")
    elif args == ["suspend", name, "-o", "json"] and phase == "before":
        state.write_text("stopping")
        emit("suspend.json")
    elif args == ["resume", name, "--wait", "1s", "-o", "json"] and phase == "stopping":
        state.write_text("resume-requested")
        emit("resume.json")
    else:
        sys.exit("unexpected fake agent-run arguments")
else:
    if args[:1] in (["--request-timeout=2s"], ["--request-timeout=25s"]):
        args = args[1:]
    if args[:2] != ["-n", "dev-agents"]:
        sys.exit("unexpected fake namespace")
    args = args[2:]
    if args[:1] == ["get"] and args[-2:] == ["-o", "json"]:
        kind = args[1]
        if kind not in ("agentsession", "pod", "pvc") or args[2] != ("home-" + name if kind == "pvc" else name):
            sys.exit("unexpected fake object")
        if phase == "stopping" and kind == "agentsession":
            emit("stopping-session.json")
        elif phase == "resume-requested" and kind == "agentsession":
            stale = json.loads((root / "session-pending.json").read_text())
            stale["status"]["phase"] = "Suspended"
            json.dump(stale, sys.stdout)
        else:
            emit({"agentsession": "session", "pod": "pod", "pvc": "home"}[kind] + "-" + snapshot + ".json")
    elif args == ["exec", name, "-c", "agent", "--", "/usr/local/bin/agentd", "version", "--format=json"]:
        emit("agent-version.json")
    elif args == ["exec", "-i", name, "-c", "agent", "--", "/usr/bin/python3", "-I", "-", "--writer"]:
        if not sys.stdin.read():
            sys.exit("writer helper source missing")
        print("writer-ready\nwriter-grace")
    elif args[:10] == ["exec", "-i", name, "-c", "agent", "--", "/usr/bin/python3", "-I", "-", "--interrupt"]:
        if args[10:] != ["--operation", os.environ["FIXTURE_OPERATION"]] or not sys.stdin.read():
            sys.exit("wrong interruption binding")
        emit("interrupted.json")
    elif args == ["wait", "agentsession/" + name, "--for=jsonpath={.status.phase}=Pending", "--timeout=30s"] and phase == "resume-requested":
        state.write_text("pending")
    elif args == ["wait", "agentsession/" + name, "--for=jsonpath={.status.codexRemoteStop.phase}=Complete", "--timeout=10m"]:
        state.write_text("after")
    elif args != ["wait", "agentsession/" + name, "--for=condition=PodReady", "--timeout=5m"]:
        sys.exit("unexpected fake kubectl arguments")
"""


class EvidenceTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.evidence = self.root / "fixture"
        self.evidence.mkdir(mode=0o700)
        self.docs = fixture()
        for name, doc in self.docs.items():
            self.write(name, doc)

    def write(self, name, obj):
        path = self.evidence / name
        path.write_text(json.dumps(obj))
        path.chmod(0o600)

    def check(self, stage, status=0):
        p = subprocess.run([sys.executable, "-I", "-B", str(HELPER), "--directory", str(self.evidence),
                            "--stage", stage, "--qualified-digest", DIGEST],
                           env={}, capture_output=True, text=True, timeout=5, check=False)
        self.assertEqual(p.returncode, status, p.stderr)
        self.assertNotIn(PRIVATE, p.stdout + p.stderr)
        return p.stdout

    def test_snapshot_checks_only_emit_bounded_evidence(self):
        self.assertEqual(json.loads(self.check("before"))["imageDigest"], DIGEST)
        self.assertEqual(self.check("operation").strip(), OPERATION)
        self.assertEqual(json.loads(self.check("pending"))["podUID"], POD)
        self.assertEqual(json.loads(self.check("after"))["replacementPodUID"], NEW_POD)

    def test_bad_boundaries_refuse(self):
        cases = [
            ("before", "agent-version.json", ("codexStopRecovery",), True),
            ("before", "pod-before.json", ("spec", "hostPID"), True),
            ("operation", "stopping-session.json", ("status", "codexRemoteStopCapability", "podUID"), NEW_POD),
            ("operation", "pod-before.json", ("spec", "nodeName"), "another-node"),
            ("operation", "pod-before.json", ("status", "containerStatuses", 0, "restartCount"), 1),
            ("pending", "pending.json", ("conditions", 0, "status"), "True"),
            ("pending", "resume.json", ("conditions", 2, "message"), NEW_POD),
            ("pending", "session-pending.json", ("status", "codexRemoteStop", "podUID"), NEW_POD),
            ("pending", "interrupted.json", ("graceElapsedNS",), 30_000_000_000),
            ("pending", "interrupted.json", ("interruptElapsedNS",), 20_000_000_000),
            ("after", "pod-after.json", ("metadata", "uid"), POD),
            ("after", "session-after.json", ("status", "codexRemoteStop", "receipt", "podUID"), NEW_POD),
        ]
        for stage, name, fields, value in cases:
            with self.subTest(stage=stage, name=name, fields=fields):
                changed = copy.deepcopy(self.docs[name])
                dst = changed
                for field in fields[:-1]:
                    dst = dst[field]
                dst[fields[-1]] = value
                self.write(name, changed)
                self.assertEqual(self.check(stage, status=2), "")
                self.write(name, self.docs[name])

    def test_before_view_cannot_count_as_ready_after(self):
        self.write("after.json", self.docs["before.json"])
        self.assertEqual(self.check("after", status=2), "")

    def test_ambiguous_capability_and_public_file_refuse(self):
        path = self.evidence / "agent-version.json"
        path.write_text('{"binary":"agentd","version":"2.115.0","codexStopRecovery":1,"codexStopRecovery":1}')
        self.check("before", status=2)
        path.write_text('{"binary":"agentd","version":"2.115.0","codexStopRecovery":1,"extra":NaN}')
        self.check("before", status=2)
        self.write("agent-version.json", self.docs["agent-version.json"])
        path.chmod(0o644)
        self.check("before", status=2)

    def test_documented_recipe_against_fake_commands(self):
        cmds = self.root / "bin"
        cmds.mkdir()
        for name in ("kubectl", "agent-run"):
            path = cmds / name
            path.write_text(f"#!{sys.executable}\n" + FAKE_CLI)
            path.chmod(0o700)
        (cmds / "python3").symlink_to(sys.executable)
        for name in ("mkdir", "sleep", "seq", "grep"):
            (cmds / name).symlink_to(shutil.which(name))
        state = self.root / "step"
        state.write_text("before")
        source = DESIGN.read_text().split("## 10. Later", 1)[1].split("### 10.2", 1)[0]
        code = "\n".join(re.findall(r"```sh\n(.*?)```", source, re.DOTALL))
        code = code.replace("ordinary-disposable-host-from-proof-story", NAME).replace(
            "qualified-pullable-agent-image-digest-from-proof-story", DIGEST)
        # Values are supplied explicitly. No kubeconfig, Kubernetes service
        # environment, credentials, or installed cluster clients are inherited.
        p = subprocess.run(["/bin/sh", "-c", code], cwd=ROOT, env={
            "PATH": str(cmds), "XDG_RUNTIME_DIR": str(self.root),
            "FIXTURE": str(self.evidence), "FIXTURE_STATE": str(state),
            "FIXTURE_HOST": NAME, "FIXTURE_OPERATION": OPERATION,
        }, capture_output=True, text=True, timeout=20, check=False)
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertNotIn(PRIVATE, p.stdout + p.stderr)
        summary = json.loads(p.stdout.splitlines()[-1])
        self.assertEqual(summary["replacementPodUID"], NEW_POD)
        self.assertEqual(summary["snapshotCheck"], "after")
