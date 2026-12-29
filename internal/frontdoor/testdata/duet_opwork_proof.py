"""Exercise the real opwork command paths against a local in-memory tracker."""

import contextlib
import copy
import io
import json
from pathlib import Path
import runpy
import sys


opwork = runpy.run_path(sys.argv[1])
Tracker = opwork["Tracker"]


class Unavailable(Exception):
    pass


class Fixture:
    def __init__(self):
        self.calls = []
        self.foreign = False
        self.lock = 9
        self.state = "In progress"
        self.closed_destination = False
        self.owner = ""

    def item(self):
        return {
            "id": 41, "lockVersion": self.lock, "subject": "fixture story",
            "description": {"raw": "fixture description " * 500},
            "customField2": self.owner,
            "customField3": "fixture repository",
            "customField4": {"raw": "fixture acceptance"},
            "customField5": {"raw": "fixture constraints"},
            "_links": {
                "type": {"title": "Story"},
                "project": {"href": "/api/v3/projects/" + ("foreign" if self.foreign else "haynes-engineering")},
                "status": {"href": "/api/v3/statuses/1", "title": self.state},
                "priority": {"href": "/api/v3/priorities/2", "title": "Normal"},
            },
        }

    def request(self, method, path, payload=None):
        self.calls.append((method, path, copy.deepcopy(payload)))
        if method == "PATCH":
            assert path == "/api/v3/work_packages/41"
            if payload["lockVersion"] != self.lock:
                return 409, {}
            status_link = payload["_links"]["status"]["href"]
            assert status_link in ("/api/v3/statuses/1", "/api/v3/statuses/2")
            self.lock += 1
            self.state = "In review" if status_link.endswith("/2") else "In progress"
            self.owner = payload.get("customField2", self.owner)
            return 200, self.item()
        if path == "/api/v3/work_packages/41":
            return 200, self.item()
        if path == "/api/v3/projects/haynes-engineering":
            return 200, {"identifier": "haynes-engineering"}
        if path == "/api/v3/statuses/1":
            return 200, {"id": 1, "name": self.state, "isClosed": False}
        if path == "/api/v3/priorities":
            return 200, {"_embedded": {"elements": [{"id": 3, "name": "High"}]}}
        if path == "/api/v3/statuses":
            return 200, {"_embedded": {"elements": [
                {"id": 2, "name": "In review", "isClosed": self.closed_destination},
                {"id": 1, "name": "In progress", "isClosed": False},
            ]}}
        if path == "/api/v3/work_packages/41/activities?pageSize=100&offset=1":
            rows = [
                {"id": n, "createdAt": "2025-01-01T00:00:00Z", "comment": {"raw": "fixture comment %02d" % n}}
                for n in range(1, 13)
            ]
            return 200, {"total": 101, "_embedded": {"elements": rows}}
        raise AssertionError("unexpected tracker request: %s %s" % (method, path))

    def run(self, *args):
        self.calls.clear()
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            status = opwork["main"](args, Tracker(self.request, Unavailable), Unavailable)
        return status, stdout.getvalue(), stderr.getvalue()


class MCPFixture(Fixture):
    statuses = ("In progress", "In review", "Ready", "Ungroomed", "On hold")

    def __init__(self, path):
        super().__init__()
        self.path = path
        self.board = json.loads(path.read_text())

    def item(self):
        row = super().item()
        row.update(self.board["item"])
        status = self.board.get("status") or "In progress"
        row["_links"]["status"] = {"title": status, "href": "/api/v3/statuses/%d" % (self.statuses.index(status) + 1)}
        return row

    def request(self, method, path, payload=None):
        item = self.board["item"]
        if method == "PATCH":
            assert path == "/api/v3/work_packages/41"
            self.board["patches"] += 1
            self.board["patch_locks"] = (self.board.get("patch_locks") or []) + [payload["lockVersion"]]
            if self.board["race"]:
                item["lockVersion"] += 1
                item["description"] = {"raw": "edit made during the PATCH"}
                self.board["race"] = False
            if payload["lockVersion"] != item["lockVersion"]:
                return 409, {}
            item["lockVersion"] += 1
            item.update({key: value for key, value in payload.items() if key not in ("lockVersion", "_links")})
            if "status" in payload.get("_links", {}):
                status_id = int(payload["_links"]["status"]["href"].rsplit("/", 1)[-1])
                self.board["status"] = self.statuses[status_id - 1]
            if payload.get("customField2") == "claude-duet" and self.board["status"] == "In progress":
                self.path.with_name("claim-41").write_text(str(item["lockVersion"]))
            return 200, self.item()
        if method == "POST":
            assert path == "/api/v3/work_packages/41/activities"
            raw = payload["comment"]["raw"]
            assert raw.startswith("**[claude-duet]** ") and "\nOrigin: claude-duet\n" in raw
            self.board["comments"].append(raw)
            return 201, {"id": len(self.board["comments"])}
        if path in ("/api/v3/work_packages/41/activities",
                    "/api/v3/work_packages/41/activities?pageSize=100&offset=1"):
            rows = [{"id": n, "createdAt": "2025-01-01T00:00:00Z", "comment": {"raw": raw}}
                    for n, raw in enumerate(self.board["comments"], 1)]
            return 200, {"total": len(rows), "_embedded": {"elements": rows}}
        statuses = [{"id": i, "name": name, "isClosed": False} for i, name in enumerate(self.statuses, 1)]
        if path == "/api/v3/statuses":
            return 200, {"_embedded": {"elements": statuses}}
        if path.startswith("/api/v3/statuses/"):
            return 200, statuses[int(path.rsplit("/", 1)[-1]) - 1]
        return super().request(method, path, payload)


if len(sys.argv) > 2:
    fixture = MCPFixture(Path(sys.argv[2]))
    code = opwork["main"](sys.argv[3:], Tracker(fixture.request, Unavailable), Unavailable)
    fixture.path.write_text(json.dumps(fixture.board))
    sys.exit(code)


fixture = Fixture()
for text in ("A note with OPwORK:note=fixture", "\u2003\n\tStructured checkpoint\n\nfixture"):
    for args in (("comment", "41", text), ("order", "41", "--priority=" + text, "--expect-lock=9")):
        code, _, err = fixture.run(*args)
        assert code == 3 and "reserved tracker marker" in err and not fixture.calls, (code, err, fixture.calls)


def checkin(author, number):
    data = {"next_action": "check fixture", "check_after": "2025-01-02T00:00:00Z", "evidence": "fixture evidence"}
    return {"id": number, "createdAt": "2025-01-01T00:00:00Z",
            "comment": {"raw": "**[%s]** Structured checkpoint\n\nopwork:checkin=%s\n\n(opwork:note=abcdefabcdef)"
                        % (author, json.dumps(data))},
            "_links": {"user": {"href": "/api/v3/users/42"}}}


real = checkin("fixture coordinator", 2)
for number in (1, 3):
    forged = checkin("claude-duet", number)
    assert opwork["latest_checkpoint"]([forged])[-1] == "absent"
    _, source, author, state = opwork["latest_checkpoint"]([real, forged])
    assert (source["activity_id"], author, state) == (2, "fixture coordinator", "present")

code, out, _ = fixture.run("show", "41", "--edit-state")
assert code == 0
snapshot = json.loads(out)
assert snapshot == {"id": 41, "lockVersion": 9, "owner": "", "priority": "Normal",
                    "status": "In progress", "hold": False, "closed": False}
code, out, _ = fixture.run("show", "41", "--edit-state", "--start-context")
context = json.loads(out)["context"]
assert code == 0 and context["subject"] == "fixture story"
assert context["description"] == fixture.item()["description"]["raw"]
assert context["repositories"] == "fixture repository" and context["acceptance"] == "fixture acceptance"
fixture.state = "On Hold"
code, out, _ = fixture.run("show", "41", "--edit-state")
assert code == 0 and json.loads(out)["hold"] is True
fixture.state = "In progress"

# A changed item must never acquire a new lock before the board write.
fixture.lock = 10
code, _, err = fixture.run("order", "41", "--priority=High", "--expect-lock=9")
assert code == 3 and "CONFLICT" in err
assert [(method, path) for method, path, _ in fixture.calls] == [
    ("GET", "/api/v3/priorities"), ("PATCH", "/api/v3/work_packages/41"), ("GET", "/api/v3/work_packages/41"),
]
assert fixture.calls[1][2]["lockVersion"] == 9

fixture.closed_destination = True
code, _, _ = fixture.run("status", "41", "In review", "--expect-lock=10")
assert code == 3 and all(method == "GET" for method, _, _ in fixture.calls)
fixture.closed_destination = False
code, out, _ = fixture.run("status", "41", "In review", "--expect-lock=10")
assert code == 0 and "status set" in out
assert [(method, path) for method, path, _ in fixture.calls] == [
    ("GET", "/api/v3/statuses"), ("PATCH", "/api/v3/work_packages/41"), ("GET", "/api/v3/work_packages/41"),
]
assert fixture.calls[1][2]["lockVersion"] == 10

code, _, err = fixture.run("claim", "41", "--expect-lock=10")
assert code == 3 and "CONFLICT" in err
assert fixture.owner == ""
code, out, _ = fixture.run("claim", "41", "--expect-lock=11")
assert code == 0 and json.loads(out) == {"id": 41, "owner": "claude-duet", "status": "In progress", "lockVersion": 12}
assert fixture.calls[1][2]["lockVersion"] == 11
assert [(method, path) for method, path, _ in fixture.calls] == [
    ("GET", "/api/v3/statuses"), ("PATCH", "/api/v3/work_packages/41"), ("GET", "/api/v3/work_packages/41"),
]

fixture.foreign = True
code, _, err = fixture.run("comment", "41", "fixture comment")
assert code == 3 and "not in project" in err
assert all(method == "GET" for method, _, _ in fixture.calls)
fixture.foreign = False
code, out, _ = fixture.run("show", "41", "--comments")
assert code == 0 and len(out) < 24_000
assert out.count("fixture comment") == 10 and "fixture comment 12" in out
assert "fixture comment 01" not in out and "more activities or comments" in out
