"""Shared agent CLI for the OpenProject backlog (project haynes-engineering).

Search first, claim, report progress, finish, create follow-ups. Standard library only,
usable by Claude Code and Codex alike, and built on agent-api.py (private API, token kept
in process memory, no delete). Nothing here is an approval gate: Tom and Meatball groom
scope, the routine lifecycle writes are yours. Run `opwork.py --help` for the commands.

  opwork.py search "text" [--status S] [--type T] [--parent ID] [--source-key K] [--all]
  opwork.py show 97 --history --relations
  opwork.py claim 97 --note "starting"          # Execution owner + In progress
  opwork.py comment 97 "progress..."            # attributed, read back
  opwork.py status 97 "In review" --note "PR #1"
  opwork.py complete 97 --evidence "tests ..."  # evidence comment + Accepted
  opwork.py create --epic 95 --origin 97 --source-key followup:97:x --subject "..."
  opwork.py groom 97 --description scope.md --acceptance -   # one field may be stdin
  opwork.py order 97 --priority High            # what goes next
  opwork.py checkpoint 97 "state..."            # explicit local record, no tracker needed
  opwork.py checkins [--owner OWNER] [--status S] -o json
  opwork.py checkpoint-update 97 --next-action TEXT --check-after UTC --evidence TEXT
  opwork.py pending | flush                     # tracker was down: list / replay notes

Updates are partial: an update sends only the fields given, with lockVersion. Formattable fields
(description, acceptance, constraints, provenance) always go out as {"raw": markdown}; a bare string
is not that form (on Studio #423 a bare-string description update left the description empty).
A create uses a positive integer id on a successful POST as a locator and reads that item back.
A response without a usable id falls back to the single source-key match; several matches stay
unresolved and are not chosen by the locator. The by-id body must be a dict whose id is a positive
int equal to that locator. It then compares, exactly (no normalization tolerance), the subject,
every non-empty Markdown field it sent, and the parent, type, starting status, project and source
key. A difference, a failed read, or any other identity is UNCERTAIN (exit 6): not confirmed,
nothing more written in that invocation (no second create, no relation), and the intent is kept
with the known id. A re-run that finds the item by its key runs the same check against what it
asks for, without the status (it may have moved on) and with provenance only required present,
and reuses the item only on a match.
Scripts that call Tracker.patch directly pass Markdown text or exactly {"raw": text}. An omitted
field is not sent. None, empty or blank text would clear the field, so it is refused (exit 3)
before any request unless the call names the field in allow_clear; then it is sent as {"raw": ""}.
Any other value is refused (exit 1) before any request. `groom` changes description, acceptance and
constraints, each from a file path or from stdin (`-`), and reads the item back. `order` sets
priority and reads the item back. No other command changes a description. A write never uses the
session identity Tom. When OPWORK_WRITE_ORIGIN is a short lowercase name, every comment and a
create's provenance carry a line `Origin: <name>`.
`show`, `groom`, `order`, `complete` and the parent epic of `create` refuse, before they print the
item or write, when that item is not in `--project`. `groom` and `order` are mutations: an applied
or uncertain change is an unconfirmed mutation with the intent retained, never "the read failed".
The retained groom record stores the field text, not the path of a temporary file. `flush` retries
the attribution note with that original text.

Every item line carries the canonical OpenProject link, for example
https://work.haynesnetwork.com/projects/haynes-engineering/work_packages/97. OPWORK_BASE_URL
overrides that default (a plain https hostname: no credentials, port, path or query); opwork prints no other links.

Session identity (the Execution owner and the comment prefix) comes from OPWORK_SESSION,
else "<OPWORK_AGENT or agent> | worktree <name> | branch <branch>". Project defaults to
OPWORK_PROJECT or haynes-engineering. A mutation is reported done only after a read back.
Exit codes: 0 ok, 1 error, 3 conflict/refused (nothing overwritten), 4 needs a decision
(possible duplicate), 5 tracker unavailable (saved locally), 6 uncertain (verify first),
7 evidence recorded but Accepted is not allowed or the form re-check failed (read-back state reported).
GET retries transient connection failures (refused, unreachable, timeout, reset, temporary DNS,
incomplete read) and HTTP 502/503/504 within about 120 seconds, with capped exponential backoff on
the same destination and credential. Denials and other 4xx stop immediately. POST/PATCH are never
automatically retried (DELETE is forbidden). UNCONFIRMED notes retain their exact body and token
locally (private 0700/0600 store, atomic writes); `pending` lists them with the token. A note whose
POST got a 2xx, or whose flush POST was started (a marker is written durably first), is never reposted:
`flush` only checks history for its token, else keeps it for manual review. If that marker cannot be
written, nothing is posted; a record write that fails after a POST is exit 6 UNCONFIRMED naming the
token. Only a record never posted is posted by `flush`, with read back before removal. Other
mutation intents stay pending for manual inspection, including any existing note token.
`flush` exits 0 when every record is posted or nothing valid is pending. A retained record keeps
its own outcome: a clean rejection is exit 1, a guard refusal is exit 3, and uncertain or manual
review is exit 6. Several retained records use precedence 6>3>1. Exit 5 (tracker unavailable) and
a local-write failure (exit 6) stop at that record and leave later records untouched. A corrupt
record is listed and does not change the exit.
"""
import argparse
import contextlib
from datetime import datetime, timezone
import importlib.util
import json
import os
import re
import subprocess
import sys
import tempfile
import time
import urllib.parse
import uuid

PROJECT = "haynes-engineering"
BASE_URL = "https://work.haynesnetwork.com"  # the verified public address; the API origin in agent-api.py is cluster-internal
LINK_PROJECT = PROJECT  # main() sets it to --project, so the link names the project the command works in
LINK_BASE = BASE_URL  # main() sets it from OPWORK_BASE_URL after validating it, before any tracker request
BASE_RULE = "OPWORK_BASE_URL must be a plain https://hostname (ASCII letters, digits, hyphens and dots; no credentials, port, path or query)"
HOSTNAME = re.compile(r"https://(?=.{1,253}/?\Z)[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*/?\Z", re.ASCII)
OWNER, REPOS, ACCEPT, CONSTRAINTS, SOURCE_KEY, PROVENANCE = "customField2", "customField3", "customField4", "customField5", "customField6", "customField11"
DESCRIPTION = "description"
# Formattable fields: every write sends {"raw": markdown}. The description was missing here until
# Studio #423 (journal 5819, 2026-11-05), so a Tracker.patch description went out as a bare string.
MARKDOWN = (DESCRIPTION, ACCEPT, CONSTRAINTS, PROVENANCE)
FIELD_NAMES = {DESCRIPTION: "description", ACCEPT: "acceptance", CONSTRAINTS: "constraints", PROVENANCE: "provenance"}
HOLDS = ("Needs answer", "Needs approval", "Paused")  # an explicit hold or pause stays one without --force
DUET_HOLDS = frozenset(name.casefold() for name in (*HOLDS, "On hold"))
RELATIONS = ("relates", "follows", "precedes", "blocks", "blocked")
REVERSE = {"follows": "precedes", "precedes": "follows", "blocks": "blocked", "blocked": "blocks", "relates": "relates"}
PARENT_OF = {"Epic": "Saga", "Story": "Epic"}
WRITE_CMDS = {"claim", "restore-duet-claim", "comment", "status", "complete", "relate", "create", "groom", "order", "checkpoint-update", "checkpoint", "flush"}
ORIGIN_NAME = re.compile(r"[a-z][a-z0-9-]{0,30}\Z")
MAX_FIELD = 200000
# A scan (search by source key or owner, create's source-key and duplicate checks) reads the
# filtered set one page at a time and keeps only the rows its caller asks for. Memory is one page
# plus the kept rows, however large the backlog is. Past a bound it refuses: a partial list would
# hide a source key and let create write a second item.
SCAN_PAGE_SIZE = 100
SCAN_MAX_PAGES = 500  # 50,000 items read
SCAN_MAX_ROWS = 2000  # rows kept, not rows read


class Fail(Exception):
    def __init__(self, message, code=1):
        super().__init__(message)
        self.code = code


class TrackerGetFail(Fail):
    def __init__(self, path, status, message):
        self.path, self.status = path.split("?")[0], status
        super().__init__("GET %s -> HTTP %s %s" % (self.path, status, message))


class ProjectScopeFail(Fail):
    pass


class GuardRefusal(Fail):
    """The existing guard's decision and read snapshot; never inferred from message text."""
    def __init__(self, message, reason, wp):
        super().__init__(message, 3)
        self.signal = {"schema": "opwork.guard.v1", "reason": reason, "message": message,
                       "id": wp["id"], "lockVersion": wp["lockVersion"],
                       "owner": text_of(wp.get(OWNER)), "status": wp["_links"]["status"]["title"],
                       "hold": wp["_links"]["status"]["title"] in HOLDS}


class LocalWriteFail(Fail):
    """A local record write failed around a POST: UNCONFIRMED (exit 6), the token named, never a traceback."""
    def __init__(self, token, what, error, wp=None):
        super().__init__("UNCONFIRMED: %s (%s); note token %s. If a POST was involved it may have landed: do not repost, inspect with `show %s --history`" % (
            what, type(error).__name__, token, wp or "ID"), 6)


def load_api():
    here = os.path.dirname(os.path.abspath(__file__))
    spec = importlib.util.spec_from_file_location("agent_api", os.path.join(here, "agent-api.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def refuse_tom(session):
    """A tracker write is never attributed to Tom."""
    folded = session.strip().lower()
    if folded == "tom" or folded.startswith("tom ") or folded.startswith("tom|"):
        raise Fail("REFUSED: opwork never writes as Tom. Nothing was sent.", 3)


def write_origin():
    """The Origin line for this process, or "" when unset. A bad name is refused before a request."""
    raw = os.environ.get("OPWORK_WRITE_ORIGIN", "")
    if not raw:
        return ""
    if not ORIGIN_NAME.match(raw):
        raise Fail("REFUSED: OPWORK_WRITE_ORIGIN must be a short lowercase name. Nothing was sent.", 3)
    return "Origin: " + raw


def with_origin(text):
    line = write_origin()
    if not line or line in text.splitlines():
        return text
    return text.rstrip("\n") + "\n\n" + line


def session_id():
    if os.environ.get("OPWORK_SESSION"):
        return os.environ["OPWORK_SESSION"]
    def git(*args):
        try:
            return subprocess.run(["git", *args], capture_output=True, text=True, timeout=10).stdout.strip()
        except (OSError, subprocess.TimeoutExpired):
            return ""
    top, branch = git("rev-parse", "--show-toplevel"), git("rev-parse", "--abbrev-ref", "HEAD")
    return "%s | worktree %s | branch %s" % (os.environ.get("OPWORK_AGENT", "agent"), os.path.basename(top) or "none", branch or "none")


def text_of(value):
    return (value or {}).get("raw", "") if isinstance(value, dict) else (value or "")


def positive_id(value):
    """A work-package id: a real int above zero. True, False and floats are not ids."""
    return value if type(value) is int and value > 0 else None


def unknown_locator(key, state):
    """A collection row has no positive int id. Do not fetch or relate using it."""
    failure = Fail("UNCERTAIN: (source key %r) %s, but the collection locator is not a usable id. Not confirmed; nothing more was written (no read, no relation)." % (key, state), 6)
    failure.output = "NOT confirmed: unknown locator"
    return failure


def identity_failure(wp_id, key, state):
    """The by-id body is not the requested item. Keep that known id and write nothing more."""
    failure = Fail("UNCERTAIN: #%d (source key %r) %s, but its read back is not item #%d. Not confirmed; nothing more was written (no second create, no origin relation). Inspect with `show %d`." % (
        wp_id, key, state, wp_id, wp_id), 6)
    failure.wp = wp_id
    failure.output = "NOT confirmed: #%d" % wp_id
    return failure


def formattable(field, value, allow_clear):
    """The text of one Formattable field update, checked before anything is sent.

    Markdown text, or exactly {"raw": text}. None, empty or blank text is a clear: refused (exit 3)
    unless allow_clear names the field, then "" (sent as {"raw": ""}). Anything else is refused
    (exit 1). Messages name the field and the type, never the value."""
    if isinstance(value, dict) and set(value) == {"raw"} and isinstance(value["raw"], str):
        value = value["raw"]
    if value is None or (isinstance(value, str) and not value.strip()):
        if field not in allow_clear:
            raise Fail("REFUSED: this update would clear %s (%s). Nothing was sent. Omit the field to keep it, or name it in allow_clear to clear it." % (
                field, "null" if value is None else "empty text"), 3)
        return ""
    if not isinstance(value, str):
        raise Fail('REFUSED: %s must be Markdown text (a string, or {"raw": string}), not %s. Nothing was sent.' % (field, type(value).__name__))
    return value


def href_id(link):
    href = (link or {}).get("href")
    return int(href.rsplit("/", 1)[-1]) if href else None


def base_url():
    """The validated link base. A strict match on the raw text, so nothing is parsed that could
    raise with the value in the message, and the value is never echoed (it may hold a secret)."""
    raw = os.environ.get("OPWORK_BASE_URL") or BASE_URL
    if not HOSTNAME.match(raw):
        raise Fail(BASE_RULE)
    return raw.rstrip("/")


def wp_url(wp_id):
    return "%s/projects/%s/work_packages/%s" % (LINK_BASE, LINK_PROJECT, wp_id)


def line(wp):
    parent = href_id(wp["_links"].get("parent"))
    owner = text_of(wp.get(OWNER))
    if duet_write(os.environ.get("OPWORK_SESSION")):
        owner = duet_identity(owner)
    return "#%s %s [%s]%s lock=%s%s %s - %s" % (wp["id"], wp["_links"]["type"]["title"], wp["_links"]["status"]["title"],
                                                " parent=#%s" % parent if parent else "", wp["lockVersion"],
                                                " owner=<%s>" % owner if owner else "", wp_url(wp["id"]), wp["subject"])


class Tracker:
    """Thin typed layer over agent-api.request. `unavailable` is the exception it raises."""

    def __init__(self, request, unavailable, project=PROJECT):
        self.request, self.unavailable, self.project, self._names = request, unavailable, project, {}

    def call(self, method, path, payload=None):
        code, data = self.request(method, path, payload)
        return code, data if isinstance(data, dict) else {}

    def get(self, path):
        code, data = self.call("GET", path)
        if code >= 400:
            raise TrackerGetFail(path, code, data.get("message", ""))
        return data

    def names(self, kind):  # name -> id for statuses / types, resolved live
        if kind not in self._names:
            self._names[kind] = {e["name"].lower(): e["id"] for e in self.get("/api/v3/" + kind)["_embedded"]["elements"]}
        return self._names[kind]

    def resolve(self, kind, name):
        ids = self.names(kind)
        if str(name).lower() not in ids:
            raise Fail("Unknown %s %r. Known: %s" % (kind[:-1], name, ", ".join(sorted(ids))))
        return ids[str(name).lower()]

    def wp(self, wp_id):
        return self.get("/api/v3/work_packages/%d" % int(wp_id))

    def project_hrefs(self):
        """Hrefs that mean this tracker's project: its id, its identifier, and the configured name."""
        cached = getattr(self, "_project_hrefs", None)
        if cached:
            return cached
        data = self.get("/api/v3/projects/%s" % urllib.parse.quote(str(self.project), safe=""))
        hrefs = set()
        for value in (self.project, data.get("identifier")):
            if isinstance(value, str) and value and "/" not in value and ".." not in value:
                hrefs.add("/api/v3/projects/" + value)
        pid = data.get("id")
        if type(pid) is int and pid > 0:
            hrefs.add("/api/v3/projects/%d" % pid)
        self._project_hrefs = hrefs
        return hrefs

    def resolve_item(self, wp_id):
        """The item, after it is shown to be in this project.

        show, groom, order, complete and create's epic use this. A miss is exit 3
        and names neither the subject nor the body. The caller writes nothing.
        """
        item = self.wp(wp_id)
        href = ""
        links = item.get("_links") if isinstance(item, dict) else None
        link = links.get("project") if isinstance(links, dict) else None
        if isinstance(link, dict) and isinstance(link.get("href"), str):
            href = link["href"]
        if href not in self.project_hrefs():
            raise ProjectScopeFail("REFUSED: #%s is not in project %s. Nothing was returned or written. An item of another project needs --project." % (wp_id, self.project), 3)
        return item

    def listing(self, filters, page=1, size=20):
        query = urllib.parse.urlencode({"filters": json.dumps(filters), "pageSize": size, "offset": page, "sortBy": '[["id","asc"]]'})
        return self.get("/api/v3/projects/%s/work_packages?%s" % (self.project, query))

    def scan(self, filters, keep=None):  # client-side matching: source keys are not server filters
        """Every page of the filtered set; the rows `keep` accepts (every row without it).

        Only kept rows are held, so a large backlog costs requests, not memory. Past the page
        bound or the kept-row bound it refuses. Returning a partial list would hide a source key."""
        rows, page, read = [], 1, 0
        while True:
            if page > SCAN_MAX_PAGES:
                raise Fail(scan_limited(), 3)
            data = self.listing(filters, page, SCAN_PAGE_SIZE)
            elements = data["_embedded"]["elements"]
            read += len(elements)
            rows += [w for w in elements if keep is None or keep(w)]
            if len(rows) > SCAN_MAX_ROWS:
                raise Fail(scan_limited(), 3)
            if read >= data["total"] or not elements:
                return rows
            page += 1

    def allowed_statuses(self, wp):
        """Statuses the native workflow lets this role reach from the current one (form check, writes nothing)."""
        code, data = self.call("POST", "/api/v3/work_packages/%d/form" % wp["id"], {"lockVersion": wp["lockVersion"]})
        if code >= 400:
            raise Fail("Form check on #%d failed HTTP %s" % (wp["id"], code))
        values = data.get("_embedded", {}).get("schema", {}).get("status", {}).get("_embedded", {}).get("allowedValues")
        return None if values is None else [v["name"] for v in values]

    def activities(self, wp_id):
        return self.get("/api/v3/work_packages/%d/activities" % int(wp_id))["_embedded"]["elements"]

    def relations(self, wp_id):
        query = urllib.parse.urlencode({"filters": json.dumps([{"involved": {"operator": "=", "values": [str(wp_id)]}}])})
        return self.get("/api/v3/relations?" + query)["_embedded"]["elements"]

    def by_source_key(self, key):
        return self.scan([{"status": {"operator": "*", "values": []}}], lambda w: text_of(w.get(SOURCE_KEY)) == key)

    def patch(self, wp, fields=None, status=None, lock=None, assignee=None, allow_clear=(), priority=None,
              working_status_only=False, confirm_claim=False):
        """PATCH only the supplied fields, with lockVersion, then read back. Conflict re-reads and
        refuses; never overwrites, never retries. Formattable fields (MARKDOWN) go out as
        {"raw": text}, checked by formattable() before any request: an omitted field is not sent,
        and a clear (None, empty or blank) needs the field named in allow_clear."""
        fields = dict(fields or {})
        allow_clear = (allow_clear,) if isinstance(allow_clear, str) else tuple(allow_clear)
        texts = {k: formattable(k, v, allow_clear) for k, v in fields.items() if k in MARKDOWN}
        payload = {"lockVersion": wp["lockVersion"] if lock is None else lock}
        payload.update({k: ({"raw": texts[k]} if k in texts else v) for k, v in fields.items()})
        links = {}
        if status:
            status_id = self.working_status_id(status) if working_status_only else self.resolve("statuses", status)
            links["status"] = {"href": "/api/v3/statuses/%d" % status_id}
        if assignee:
            links["assignee"] = {"href": "/api/v3/users/%d" % assignee}
        if priority:
            links["priority"] = {"href": "/api/v3/priorities/%d" % self.resolve("priorities", priority)}
        if links:
            payload["_links"] = links
        try:
            code, data = self.call("PATCH", "/api/v3/work_packages/%d" % wp["id"], payload)
        except self.unavailable:
            code, data = None, {}  # the write may or may not have landed: the read back decides
        if code == 409:
            now = self.wp(wp["id"])
            raise Fail("CONFLICT: #%d changed since it was read (lock %s -> %s). Not overwritten. Now: %s" % (wp["id"], payload["lockVersion"], now["lockVersion"], line(now)), 3)
        if code is not None and code >= 400:
            raise Fail("PATCH #%d rejected HTTP %s: %s" % (wp["id"], code, data.get("message", data.get("raw", ""))))
        now = self.wp(wp["id"])  # tracker still down: the caller reports unavailable
        priority_title = ((now.get("_links") or {}).get("priority") or {}).get("title", "")
        if confirm_claim and (code is None or not 200 <= code < 300
                              or data.get("lockVersion") != payload["lockVersion"] + 1
                              or now.get("lockVersion") != data.get("lockVersion")):
            raise Fail("UNCERTAIN: no exact receipt for the claim on #%d. Read the item before retrying." % wp["id"], 6)
        ok = all(text_of(now.get(k)) == texts.get(k, v) for k, v in fields.items()) and (not status or now["_links"]["status"]["title"].lower() == status.lower()) \
            and (not assignee or (now["_links"].get("assignee") or {}).get("href") == "/api/v3/users/%d" % assignee) \
            and (not priority or priority_title.lower() == priority.lower())
        if not ok and code is None:
            raise Fail("NOT APPLIED: tracker error on the update of #%d; read back shows no change, safe to retry: %s" % (wp["id"], line(now)), 5)
        if not ok:
            raise Fail("UNCERTAIN: read back of #%d does not show the update: %s" % (wp["id"], line(now)), 6)
        return now

    def working_status_id(self, name):
        rows = self.get("/api/v3/statuses")["_embedded"]["elements"]
        matches = [row for row in rows if row.get("name") == name]
        if (len(matches) != 1 or matches[0].get("isClosed") is not False
                or not positive_id(matches[0].get("id")) or name.casefold() in DUET_HOLDS):
            raise Fail("REFUSED: the destination is not a working status. Nothing was sent.", 3)
        return matches[0]["id"]

    def comment(self, wp_id, text, session):
        check_duet_comment(text, session)
        token = uuid.uuid4().hex[:12]
        body = "**[%s]** %s\n\n(opwork:note=%s)" % (session, with_origin(text), token)
        return self.post_note(wp_id, body, token)

    def post_note(self, wp_id, body, token):
        def seen():
            return next((a for a in self.activities(wp_id) if "opwork:note=" + token in text_of(a.get("comment"))), None)
        try:
            code, data = self.call("POST", "/api/v3/work_packages/%d/activities" % wp_id, {"comment": {"raw": body}})
        except self.unavailable as down:
            down.token, down.body = token, body  # preserve the exact post for idempotent flush
            raise
        if code >= 400:
            failure = Fail("Comment on #%d rejected HTTP %s: %s" % (wp_id, code, data.get("message", "")))
            failure.rejected = code  # a clean 4xx answer: the server refused it, nothing was created
            raise failure
        # A 2xx means the server accepted the note: remember that, so no later flush reposts it.
        posted = {}
        if 200 <= code < 300:
            posted = {"post_status": code, "activity_id": data["id"] if isinstance(data.get("id"), int) and not isinstance(data.get("id"), bool) else None}

        def uncertain(message):
            failure = Fail(message, 6)
            failure.token, failure.body, failure.posted = token, body, posted
            return failure
        try:
            found = seen()  # success is the read back, not the 201
        except self.unavailable as down:
            down.token, down.body, down.posted = token, body, posted
            raise
        except (Fail, KeyError, TypeError, AttributeError, ValueError) as error:
            raise uncertain("UNCONFIRMED: comment on #%d was posted (HTTP %s) but the read back failed (%s); note token %s may have landed. Do not repost; inspect with `show %d --history`" % (wp_id, code, type(error).__name__, token, wp_id)) from error
        if not found:
            raise uncertain("UNCONFIRMED: comment on #%d not visible on read back (HTTP %s); note token %s may have landed. `flush` only checks history for it and never reposts it; inspect with `show %d --history`" % (wp_id, code, token, wp_id))
        return found

    def find_relation(self, from_id, to_id, kind):
        """`from kind to`, as stored either way round: (from,to,kind) or (to,from,reverse kind)."""
        for rel in self.relations(from_id):
            ends = (href_id(rel["_links"]["from"]), href_id(rel["_links"]["to"]))
            if (ends, rel["type"]) in (((from_id, to_id), kind), ((to_id, from_id), REVERSE[kind])):
                return rel

    def relate(self, from_id, to_id, kind):
        rel = self.find_relation(from_id, to_id, kind)
        if rel:
            return rel, False
        code, data = self.call("POST", "/api/v3/work_packages/%d/relations" % from_id, {"type": kind, "_links": {"to": {"href": "/api/v3/work_packages/%d" % to_id}}})
        if code >= 400:
            raise Fail("Relation #%d %s #%d rejected HTTP %s: %s" % (from_id, kind, to_id, code, data.get("message", "")))
        rel = self.find_relation(from_id, to_id, kind)  # OpenProject may store follows/blocked in the canonical orientation
        if rel:
            return rel, True
        raise Fail("UNCERTAIN: relation #%d %s #%d not visible on read back" % (from_id, kind, to_id), 6)


# ---- commands: each returns printable text -----------------------------------------------

def cmd_ping(t, a, session):
    me = t.get("/api/v3/users/me")
    return "ok: %s (user %s), project %s, session <%s>" % (me["login"], me["id"], t.project, session)


def cmd_search(t, a, session):
    filters = []
    if a.status:
        filters.append({"status": {"operator": "=", "values": [str(t.resolve("statuses", s)) for s in a.status.split(",")]}})
    else:
        filters.append({"status": {"operator": "*" if a.all else "o", "values": []}})
    if a.type:
        filters.append({"type": {"operator": "=", "values": [str(t.resolve("types", a.type))]}})
    if a.parent:
        filters.append({"parent": {"operator": "=", "values": [str(a.parent)]}})
    if a.text:
        filters.append({"subjectOrId": {"operator": "**", "values": [a.text]}})
    if a.source_key or a.owner:  # not server filters: scan the filtered set and match here
        rows = t.scan(filters, lambda w: (not a.source_key or text_of(w.get(SOURCE_KEY)) == a.source_key) and (not a.owner or a.owner.lower() in text_of(w.get(OWNER)).lower()))
        total, rows = len(rows), rows[(a.page - 1) * a.limit:a.page * a.limit]
    else:
        data = t.listing(filters, a.page, a.limit)
        total, rows = data["total"], data["_embedded"]["elements"]
    out = [line(w) for w in rows]
    out.append("-- %d of %d (page %d, %d per page%s)" % (len(rows), total, a.page, a.limit, "; use --page %d for more" % (a.page + 1) if a.page * a.limit < total else ""))
    return "\n".join(out)


# Check-in metadata is an attributed comment, not a workflow transition. The latest
# visible structured comment wins; an incomplete activity page never proves absence.
CHECKIN_MARKER = "opwork:checkin="


def utc_time(value):
    try:
        parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
        return parsed.astimezone(timezone.utc) if parsed.tzinfo else None
    except (ValueError, TypeError, AttributeError):
        return None


def activity_page(t, wp_id):
    data = t.get("/api/v3/work_packages/%d/activities?pageSize=100&offset=1" % wp_id)
    rows = (data.get("_embedded") if isinstance(data.get("_embedded"), dict) else {}).get("elements")
    total = data.get("total")
    if not isinstance(rows, list) or any(not isinstance(x, dict) for x in rows) or not isinstance(total, int) or isinstance(total, bool) or total < len(rows):
        raise Fail("Malformed activity collection: elements or total missing/invalid")
    return rows, total <= len(rows)


def remote_checkpoint_candidate(activity):
    comment = text_of(activity.get("comment"))
    return not comment.startswith("**[claude-duet]** ") and CHECKIN_MARKER in comment


def latest_checkpoint(acts):
    candidates = [x for x in acts if remote_checkpoint_candidate(x)]
    if not candidates:
        return {}, None, None, "absent"
    try:
        if any(not utc_time(x.get("createdAt")) or type(x.get("id")) is not int for x in candidates):
            raise ValueError("invalid activity identity")
        act = max(candidates, key=lambda x: (utc_time(x["createdAt"]), x["id"]))
        comment = text_of(act.get("comment"))
        links = act.get("_links")
        user = links.get("user") if isinstance(links, dict) else None
        actor = re.fullmatch(r"/api/v3/users/([1-9][0-9]*)", user.get("href", "")) if isinstance(user, dict) and isinstance(user.get("href"), str) else None
        author = re.match(r"^\*\*\[([^]\n]+)\]\*\* Structured checkpoint\n\n", comment)
        if not author or not re.search(r"\(opwork:note=[0-9a-f]{12}\)", comment) or not actor:
            raise ValueError("invalid envelope")
        meta = json.loads(comment.split(CHECKIN_MARKER, 1)[1].split("\n", 1)[0])
        if not isinstance(meta, dict) or any(not isinstance(meta.get(k), str) or not meta[k].strip() for k in ("next_action", "check_after", "evidence")) or not utc_time(meta["check_after"]):
            raise ValueError("invalid required fields")
        if any(meta.get(k) is not None and (not isinstance(meta[k], str) or not meta[k].strip()) for k in ("last_verified", "handoff")) or (meta.get("last_verified") and not utc_time(meta["last_verified"])) or any(meta.get(k) is not None and not isinstance(meta[k], bool) for k in ("ack", "stale", "blocked", "deployed")):
            raise ValueError("invalid optional fields")
        source = {"activity_id": act["id"], "created_at": act["createdAt"], "author": user.get("title") or "user#%s" % actor.group(1)}
        return meta, source, author.group(1), "present"
    except (ValueError, TypeError):
        return {}, None, None, "malformed"


def cmd_checkins(t, a, session):
    filters = [{"status": {"operator": "=", "values": [str(t.resolve("statuses", x)) for x in a.status.split(",")]}}] if a.status else [{"status": {"operator": "o", "values": []}}]
    data = t.listing(filters, a.page, a.limit)
    rows = (data.get("_embedded") if isinstance(data.get("_embedded"), dict) else {}).get("elements")
    total = data.get("total")
    if not isinstance(rows, list) or any(not isinstance(x, dict) for x in rows) or not isinstance(total, int) or isinstance(total, bool) or total < 0:
        raise Fail("Malformed work item collection: elements or total missing/invalid")
    now = datetime.now(timezone.utc)
    result = []
    for w in rows:
        owner = text_of(w.get(OWNER))
        if a.owner and a.owner.lower() not in owner.lower():
            continue
        acts, complete = activity_page(t, w["id"])
        meta, source, _, checkpoint = latest_checkpoint(acts)
        if not complete:
            meta = {}  # an unseen newer comment may supersede every visible value
        check = utc_time(meta.get("check_after"))
        status = w.get("_links", {}).get("status", {}).get("title") or "Unknown"
        reasons = []
        if check and check <= now: reasons.append("due")
        if meta.get("ack") is False: reasons.append("missing_ack")
        if meta.get("stale") is True: reasons.append("stale")
        if meta.get("blocked") is True or status in HOLDS: reasons.append("blocked")
        if meta.get("deployed") is True and status != "Accepted": reasons.append("deployed_not_accepted")
        if not reasons: reasons.append("unknown")
        result.append({"id": w["id"], "subject": w.get("subject"), "url": wp_url(w["id"]), "status": status, "owner": owner or "Unknown", "reasons": reasons,
                       "next_action": meta.get("next_action") or "Unknown", "check_after": meta.get("check_after") if check else "Unknown",
                       "evidence": meta.get("evidence") or "Unknown", "last_verified": meta.get("last_verified") or "Unknown", "handoff": meta.get("handoff") or "Unknown",
                       "provenance": text_of(w.get(PROVENANCE)) or "Unknown", "comment_source": source,
                       "metadata": checkpoint if complete else "unknown", "history_complete": complete})
    return json.dumps({"items": result, "page": a.page, "page_size": a.limit, "total_before_owner_filter": data.get("total"), "has_more": a.page * a.limit < total, "owner_filter_scope": "selected page", "owner_match_total": "Unknown"}, sort_keys=True)


def cmd_checkpoint_update(t, a, session):
    w = t.wp(a.id)
    guard(w, session, False)
    if not a.next_action.strip() or not a.evidence.strip():
        raise Fail("next-action and evidence must not be empty")
    if a.handoff is not None and not a.handoff.strip():
        raise Fail("handoff must not be empty")
    if not utc_time(a.check_after):
        raise Fail("check-after must be an ISO 8601 timestamp with timezone")
    if a.last_verified is not None and not utc_time(a.last_verified):
        raise Fail("last-verified must be an ISO 8601 timestamp with timezone")
    meta = {"next_action": a.next_action, "check_after": a.check_after, "evidence": a.evidence, "last_verified": a.last_verified, "handoff": a.handoff,
            "ack": a.ack, "stale": a.stale, "blocked": a.blocked, "deployed": a.deployed}
    text = "Structured checkpoint\n\n" + CHECKIN_MARKER + json.dumps(meta, separators=(",", ":"), sort_keys=True)
    # Re-read before posting, refusing an owner/status race.
    refresh(t, w, None)
    token = uuid.uuid4().hex[:12]
    body = "**[%s]** %s\n\n(opwork:note=%s)" % (session, text, token)
    try:
        found = t.post_note(a.id, body, token)
    except t.unavailable as down:
        try:
            save_pending("structured_note", token, wp=a.id, session=session, text=text, **posted_fields(down))
        except LocalWriteFail as saving:
            raise Fail("TRACKER UNAVAILABLE: %s.\nWhether the write reached OpenProject is UNCONFIRMED.\n%s" % (down, saving), 6) from None
        raise
    except Fail as error:
        if error.code == 6:
            try:
                path, _ = save_pending("structured_note", token, wp=a.id, session=session, text=text, **posted_fields(error))
            except LocalWriteFail as saving:
                raise Fail("%s\n%s" % (error, saving), 6) from None
            raise Fail("%s\nQueued locally: %s. Do not rerun checkpoint-update; `flush` deduplicates using the same token." % (error, path), 6)
        raise
    try:
        refresh(t, w, None)
    except t.unavailable as error:
        raise Fail("Checkpoint %s recorded on #%d (read back); final owner/status refresh unavailable: %s. Do not blindly retry." % (found.get("id"), a.id, error), 6)
    except Fail as error:
        raise Fail("Checkpoint %s recorded on #%d (read back); final refresh: %s. Do not blindly retry." % (found.get("id"), a.id, error), 6)
    return "checkpoint %s recorded on #%d (read back)" % (found.get("id"), a.id)


def clip(text, limit, full):
    return text if full or len(text) <= limit else "%s [truncated %d chars; use --full]" % (text[:limit], len(text) - limit)


def scan_limited():
    return "REFUSED: the scan stopped at its limit (%d pages of %d items, or %d matching rows). Nothing more was read or written." % (
        SCAN_MAX_PAGES, SCAN_PAGE_SIZE, SCAN_MAX_ROWS)


HANDOFF_OWNER = re.compile(r"agent \| worktree ([a-z0-9][a-z0-9-]{0,79}) \| branch agent/\1", re.ASCII)
DUET_SESSION_OWNER = re.compile(r"[a-z][a-z0-9-]{0,30} \| worktree ([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?) \| branch agent/\1")
HANDOFF_PROJECT = re.compile(r"[a-z0-9][a-z0-9-]{0,99}", re.ASCII)
HANDOFF_STATES = {"Ungroomed", "Proposed", "Ready", "In progress", "In review",
                  "Accepted", "Rejected", "Closed", "Cancelled", "Blocked", *HOLDS}


def handoff_snapshot(w, item):
    if type(w.get("id")) is not int or w["id"] != item or type(w.get("lockVersion")) is not int or w["lockVersion"] < 0:
        raise ValueError("invalid work-item identity")
    updated = utc_time(w.get("updatedAt"))
    if updated is None:
        raise ValueError("missing work-item update time")
    return w["lockVersion"], updated, text_of(w.get(OWNER)), w["_links"]["status"]["title"]


def handoff_checkpoint(acts, complete, owner, now):
    if not complete:
        return "incomplete", None
    meta, source, author, observation = latest_checkpoint(acts)
    if source is None:
        return observation, None
    created = utc_time(source["created_at"])
    if created > now or source["activity_id"] <= 0:
        return "malformed", None
    ref = {"kind": "structured-checkpoint", "activityId": source["activity_id"], "createdAt": created.isoformat()}
    if owner == "Unknown" or author != owner:
        return "owner-unconfirmed", ref
    if meta.get("blocked") is True or meta.get("ack") is False:
        return "blocked", ref
    if meta.get("stale") is True or utc_time(meta["check_after"]) <= now:
        return "stale", ref
    return "present", ref


def handoff_next_action(status, owner, checkpoint):
    if status in HOLDS:
        return "Keep the recorded hold and confirm its disposition with the owner."
    if status in {"Accepted", "Rejected", "Closed", "Cancelled"}:
        return "Keep the recorded end state and use the item evidence for any authorized follow-up."
    if status in {"Unknown", "Blocked"} or checkpoint == "blocked":
        return "Keep the work paused until its current state and next action are verified."
    if checkpoint == "present":
        return "A checkpoint carries the recorded owner's label. Its author is unverified. Confirm custody with the recorded owner before acting."
    if owner == "Unknown":
        return "Confirm an accountable owner and a durable checkpoint before pickup."
    return "Confirm custody and the next action with the recorded owner before pickup."


def show_handoff(t, a):
    if a.id < 1 or a.history or a.relations or a.full:
        raise Fail("handoff requires a positive item ID without history, relations or full flags")
    if not HANDOFF_PROJECT.fullmatch(t.project):
        raise Fail("handoff tracker unavailable", 5)
    try:
        before = handoff_snapshot(t.resolve_item(a.id), a.id)
        acts, complete = activity_page(t, a.id)
        if before != handoff_snapshot(t.resolve_item(a.id), a.id):
            raise ValueError("item changed")
        lock, updated, owner, state = before
        now = datetime.now(timezone.utc)
        owner = owner if HANDOFF_OWNER.fullmatch(owner) else "Unknown"
        state = state if state in HANDOFF_STATES else "Unknown"
        checkpoint, ref = handoff_checkpoint(acts, complete, owner, now)
        evidence = [ref] if ref else []
        if complete:
            visible = [(created, act["id"]) for act in acts
                       if type(act.get("id")) is int and act["id"] > 0
                       and (created := utc_time(act.get("createdAt"))) is not None and created <= now]
            if visible:
                created, journal = max(visible)
                if not ref or ref["activityId"] != journal:
                    evidence.append({"kind": "visible-journal", "activityId": journal, "createdAt": created.isoformat()})
        return json.dumps({
            "schema": "dev-env.work-item-handoff", "version": 1, "owner": owner,
            "source": {"system": "OpenProject", "url": wp_url(a.id), "lockVersion": lock,
                       "updatedAt": updated.isoformat(), "checkpoint": checkpoint},
            "targetScope": {"project": t.project, "item": a.id},
            "workState": {"status": state, "hold": None if state == "Unknown" else state in HOLDS},
            "evidence": evidence, "nextAction": handoff_next_action(state, owner, checkpoint),
            "capturedAt": now.isoformat(),
        }, sort_keys=True)
    except ProjectScopeFail:
        raise Fail("handoff read refused", 3) from None
    except TrackerGetFail as failure:
        if failure.status in (401, 403):
            raise Fail("handoff read refused", 3) from None
        if failure.status == 404 and failure.path == "/api/v3/work_packages/%d" % a.id:
            raise Fail("resource not found", 4) from None
        raise Fail("handoff tracker unavailable", 5) from None
    except (Fail, AttributeError, KeyError, TypeError, ValueError):
        raise Fail("handoff tracker unavailable", 5) from None


def cmd_show(t, a, session):
    if (a.comments or a.comments_json or a.edit_state or a.start_context or
            any(value is not None for value in (a.output_limit, a.comment_id, a.comment_limit))) and not duet_write(session):
        raise Fail("These show options are only available to Claude Duet.", 3)
    if a.handoff_json:
        return show_handoff(t, a)
    w = t.resolve_item(a.id)
    if a.edit_state:
        return duet_edit_state(t, w, a.start_context, a.output_limit)
    if a.comment_id is not None or a.comments_json:
        limit = min(max(a.comment_limit or 16384, 1), 16384)
        if a.comment_id is not None:
            return duet_read_comment(t, w, a.comment_id, limit)
        return duet_comment_view(t, w, limit)
    if a.comments:
        return duet_show_comments(t, w, a.output_limit or 24000)
    out = [line(w), "  source-key: %s" % text_of(w.get(SOURCE_KEY)), "  repos: %s" % text_of(w.get(REPOS)),
           "  acceptance: %s" % text_of(w.get(ACCEPT)).replace("\n", "\n    "), "  constraints: %s" % text_of(w.get(CONSTRAINTS)).replace("\n", "\n    "),
           "  description: %s" % text_of(w.get("description")).replace("\n", "\n    ")]
    if a.relations:
        for r in t.relations(a.id):
            out.append("  relation: #%s %s #%s" % (href_id(r["_links"]["from"]), r["type"], href_id(r["_links"]["to"])))
    if a.history:
        for act in t.activities(a.id):
            who, when = act["_links"]["user"].get("title") or "user#%s" % href_id(act["_links"]["user"]), act["createdAt"]
            out.append("  [%s %s] %s %s" % (act.get("id"), when, who, clip(text_of(act.get("comment")).replace("\n", " "), 600, a.full)))
            out += ["      change: " + clip(text_of(d).replace("\n", " "), 200, a.full) for d in act.get("details", [])]
    return "\n".join(out)


DUET_CONTEXT_FIELDS = (("subject", "subject"), ("description", DESCRIPTION), ("acceptance", ACCEPT),
                       ("constraints", CONSTRAINTS), ("repositories", REPOS))


def duet_edit_state(t, w, start_context, output_limit):
    link = w["_links"]["status"]
    status_id = href_id(link)
    if not positive_id(status_id):
        raise Fail("Cannot verify the item's status.", 3)
    status = t.get("/api/v3/statuses/%d" % status_id)
    if status.get("id") != status_id or status.get("name") != link.get("title") or type(status.get("isClosed")) is not bool:
        raise Fail("Cannot verify the item's status.", 3)
    state = {"id": w["id"], "lockVersion": w["lockVersion"], "owner": text_of(w.get(OWNER)),
             "status": status["name"], "hold": status["name"].casefold() in DUET_HOLDS, "closed": status["isClosed"],
             "priority": w["_links"].get("priority", {}).get("title", "")}
    if start_context:
        context = {}
        for name, field in DUET_CONTEXT_FIELDS:
            context[name] = text_of(w.get(field))
            if len(json.dumps(context, ensure_ascii=False).encode("utf-8")) > (output_limit or 65536):
                state["contextTooLarge"] = name
                break
        else:
            state["context"] = context
    return json.dumps(state, ensure_ascii=False)


def duet_identity(value):
    return re.sub("meatball", "[redacted]", value, flags=re.IGNORECASE)


def duet_show_fields(w):
    out = [line(w), "  source-key: " + duet_identity(text_of(w.get(SOURCE_KEY))),
           "  repos: " + text_of(w.get(REPOS))]
    out.extend("  %s: %s" % (name, text_of(w.get(field))) for name, field in DUET_CONTEXT_FIELDS[1:4])
    return out


def duet_activity_comment(activity, limit):
    number = positive_id(activity.get("id"))
    date = utc_time(activity.get("createdAt"))
    text = text_of(activity.get("comment"))
    if not number or not text:
        return None
    user = activity.get("_links", {}).get("user", {}).get("title") or "unknown"
    user = duet_identity(user) if isinstance(user, str) and len(user.encode("utf-8")) <= 256 else "unknown"
    over_limit = len(text.encode("utf-8")) > limit
    return {"id": number, "createdAt": date.isoformat() if date else "", "author": user,
            "text": "" if over_limit else text, "overLimit": over_limit}


def duet_comment_view(t, w, limit):
    activities, complete = activity_page(t, w["id"])
    comments = [row for act in activities if (row := duet_activity_comment(act, limit)) is not None]
    comments.sort(key=lambda row: (row["createdAt"], row["id"]), reverse=True)
    return json.dumps({"lines": duet_show_fields(w), "comments": comments[:10], "more": not complete or len(comments) > 10},
                      ensure_ascii=False)


def duet_read_comment(t, w, number, limit):
    missing = "No comment with that number belongs to this item."
    if not positive_id(number):
        raise Fail(missing, 3)
    try:
        act = t.get("/api/v3/activities/%d" % number)
    except TrackerGetFail as err:
        if err.status in (403, 404):
            raise Fail(missing, 3) from err
        raise
    if act.get("id") != number or act.get("_links", {}).get("workPackage", {}).get("href") != "/api/v3/work_packages/%d" % w["id"]:
        raise Fail(missing, 3)
    row = duet_activity_comment(act, limit)
    if row is None:
        raise Fail(missing, 3)
    if row["overLimit"]:
        raise Fail("The full comment exceeds the size limit.", 3)
    return json.dumps(row, ensure_ascii=False)


def duet_show_comments(t, w, output_limit):
    def quote(value, limit):
        # Cutting an excerpt can expose the start of an unrecognized credential.
        return json.dumps(value if len(value) <= limit else "[truncated]", ensure_ascii=False)

    out = duet_show_fields(w)
    more = "  [more activities or comments may exist]"
    size = sum(len(row.encode("utf-8")) + 1 for row in (*out[:3], "  comments:", more))
    if size > output_limit:
        raise Fail("REFUSED: item metadata exceeds the output cap.", 3)
    for row, label in zip(out[3:], ("scope (description)", "acceptance", "constraints")):
        size += len(row.encode("utf-8")) + 1
        if size > output_limit:
            raise Fail("REFUSED: %s would be cut by the output cap. No partial field was returned." % label, 3)
    out.append("  comments:")
    activities, complete = activity_page(t, w["id"])
    comments = [a for a in activities if text_of(a.get("comment"))]
    comments.sort(key=lambda a: (str(a.get("createdAt", "")), positive_id(a.get("id")) or 0), reverse=True)
    for act in comments[:10]:
        who = duet_identity(act.get("_links", {}).get("user", {}).get("title") or "unknown")
        text = text_of(act["comment"])
        row = "  [%s %s] %s %s" % (act.get("id"), act.get("createdAt"), quote(who, 80), quote(text, 280))
        size += len(row.encode("utf-8")) + 1
        if size > output_limit:
            complete = False
            break
        out.append(row)
    if not complete or len(comments) > 10:
        out.append(more)
    return "\n".join(out)


def duet_write(session):
    return session == "claude-duet" and os.environ.get("OPWORK_WRITE_ORIGIN") == session


def check_duet_comment(text, session):
    if duet_write(session) and ("opwork:" in text.casefold() or text.lstrip().startswith("Structured checkpoint")):
        raise Fail("REFUSED: comment contains a reserved tracker marker. Nothing was sent.", 3)


def duet_locked_item(a):
    """The front door already read, scoped and guarded this item at this lock."""
    if not positive_id(a.id) or a.expect_lock is None or a.expect_lock < 0:
        raise Fail("REFUSED: a checked item lock is required. Nothing was sent.", 3)
    return {"id": a.id, "lockVersion": a.expect_lock}


def read_field(spec, label, newline=None):
    """One groom field: a file path, or '-' for stdin. The text is never echoed in an error."""
    try:
        if spec == "-":
            data = sys.stdin.read(MAX_FIELD + 1)
        else:
            with open(spec, "r", encoding="utf-8", newline=newline) as handle:
                data = handle.read(MAX_FIELD + 1)
    except (OSError, UnicodeError):
        raise Fail("REFUSED: could not read %s. Nothing was sent." % label, 3) from None
    if len(data) > MAX_FIELD:
        raise Fail("REFUSED: %s is too long. Nothing was sent." % label, 3)
    return data


def field_block(w):
    return "\n".join(["  acceptance: %s" % text_of(w.get(ACCEPT)).replace("\n", "\n    "),
                      "  constraints: %s" % text_of(w.get(CONSTRAINTS)).replace("\n", "\n    "),
                      "  description: %s" % text_of(w.get(DESCRIPTION)).replace("\n", "\n    ")])


def cmd_groom(t, a, session):
    specs = (("description", DESCRIPTION, a.description), ("acceptance", ACCEPT, a.acceptance), ("constraints", CONSTRAINTS, a.constraints))
    chosen = [(label, field, spec) for label, field, spec in specs if spec is not None]
    if not chosen:
        raise Fail("REFUSED: groom needs at least one of --description, --acceptance or --constraints. Nothing was sent.", 3)
    if sum(1 for _, _, spec in chosen if spec == "-") > 1:
        raise Fail("REFUSED: only one field can be read from stdin. Nothing was sent.", 3)
    duet = duet_write(session)
    fields = {field: read_field(spec, label, newline="" if duet else None) for label, field, spec in chosen}
    note = "Groomed %s." % ", ".join(label for label, _, _ in chosen)
    # Text, not the temp path the front door removes after this process exits.
    a.retained = {"fields": {label: fields[field] for label, field, _ in chosen}, "note": note}
    w = duet_locked_item(a) if duet else t.resolve_item(a.id)
    t.patch(w, fields, lock=a.expect_lock)
    t.comment(a.id, note, session)
    now = t.wp(a.id)
    return "groomed (read back): " + line(now) + ("" if duet else "\n" + field_block(now))


def cmd_order(t, a, session):
    if not isinstance(a.priority, str) or not a.priority.strip():
        raise Fail("REFUSED: --priority is required. Nothing was sent.", 3)
    a.retained = {"priority": a.priority, "note": "Priority -> %s." % a.priority.strip()}
    if duet_write(session):
        check_duet_comment(a.priority, session)
        now = t.patch(duet_locked_item(a), priority=a.priority, lock=a.expect_lock)
        title = now["_links"]["priority"]["title"]
        a.retained["note"] = "Priority -> %s." % title
        t.comment(a.id, a.retained["note"], session)
        return "ordered (read back): " + line(now) + "\n  priority: " + title
    w = t.resolve_item(a.id)
    current = ((w.get("_links") or {}).get("priority") or {}).get("title", "")
    if current.lower() == a.priority.lower():
        return "ordered (read back): " + line(w) + "\n  priority: " + current
    t.patch(w, priority=a.priority, lock=a.expect_lock)
    now = t.wp(a.id)
    title = ((now.get("_links") or {}).get("priority") or {}).get("title", "")
    note = "Priority -> %s." % title
    a.retained["note"] = note
    t.comment(a.id, note, session)
    now = t.wp(a.id)
    title = ((now.get("_links") or {}).get("priority") or {}).get("title", title)
    return "ordered (read back): " + line(now) + "\n  priority: " + title


def guard(w, session, force):
    status, owner = w["_links"]["status"]["title"], text_of(w.get(OWNER))
    if status in HOLDS and not force:
        raise GuardRefusal("REFUSED: #%d is [%s], an explicit hold. Wait for the answer/approval; --force only with explicit authorization." % (w["id"], status), "hold", w)
    if owner and owner != session and not force:
        raise GuardRefusal("REFUSED: #%d is owned by <%s>, not this session. Not overwritten; coordinate or use --force (takeover)." % (w["id"], owner), "ownership", w)


def cmd_claim(t, a, session):
    if duet_write(session):
        now = t.patch(duet_locked_item(a), {OWNER: session}, "In progress", a.expect_lock,
                      working_status_only=True, confirm_claim=True)
        if a.note:
            t.comment(a.id, "Claimed. " + a.note, session)
        return json.dumps({"id": now["id"], "lockVersion": now["lockVersion"], "owner": text_of(now.get(OWNER)),
                           "status": now["_links"]["status"]["title"]})
    w = t.wp(a.id)
    if w["_links"]["status"].get("title") == "Accepted":
        raise Fail("REFUSED: #%d is already Accepted (closed)" % w["id"], 3)
    guard(w, session, a.force)
    assignee = None
    if a.assignee:  # optional native assignee; never Tom automatically
        assignee = t.get("/api/v3/users/me")["id"] if a.assignee == "me" else int(a.assignee)
        if a.assignee != "me" and assignee not in [u["id"] for u in t.get("/api/v3/work_packages/%d/available_assignees" % w["id"])["_embedded"]["elements"]]:
            raise Fail("User %d is not an available assignee for #%d" % (assignee, w["id"]))
    now = t.patch(w, {OWNER: session}, "In progress", a.expect_lock, assignee)
    if a.note:
        t.comment(a.id, "Claimed. " + a.note, session)
    return "claimed (read back): " + line(now)


def cmd_restore_duet_claim(t, a, session):
    if not duet_write(session):
        raise Fail("REFUSED: this command is for Claude Duet.", 3)
    duet_locked_item(a)
    if a.owner not in ("", session) and not DUET_SESSION_OWNER.fullmatch(a.owner):
        raise Fail("REFUSED: the previous execution owner is invalid.", 3)
    w = t.resolve_item(a.id)
    if w.get("lockVersion") != a.expect_lock:
        raise Fail("CONFLICT: the item changed after the claim.", 3)
    if text_of(w.get(OWNER)) != session or w["_links"]["status"]["title"] != "In progress":
        raise Fail("REFUSED: the checked Claude Duet claim is no longer present.", 3)
    t.patch(w, {OWNER: a.owner}, a.status, a.expect_lock, working_status_only=True)
    return "previous owner and status restored (read back)"


def cmd_comment(t, a, session):
    if duet_write(session):
        check_duet_comment(a.text, session)
        t.resolve_item(a.id)
    try:
        found = t.comment(a.id, a.text, session)
    except Fail as error:
        if error.code == 6 and hasattr(error, "token"):
            try:
                path, _ = save_pending("note", error.token, wp=a.id, session=session, text=a.text, body=error.body, **posted_fields(error))
            except LocalWriteFail as saving:
                raise Fail("%s\n%s" % (error, saving), 6) from None
            raise Fail("%s. Saved locally: %s" % (error, path), 6)
        raise
    return "comment %s recorded on #%d (read back)" % (found.get("id"), a.id)


def cmd_status(t, a, session):
    if duet_write(session):
        release = a.state == "Ungroomed"
        fields = {OWNER: ""} if release else None
        now = t.patch(duet_locked_item(a), fields, status=a.state, lock=a.expect_lock, working_status_only=True)
        if release:
            return "claim released (read back): " + line(now)
        return "status set (read back): " + line(now)
    w = t.wp(a.id)
    guard(w, session, a.force)
    now = t.patch(w, status=a.state, lock=a.expect_lock)  # note only after the change took effect
    if a.note:
        t.comment(a.id, "Status -> %s. %s" % (a.state, a.note), session)
    return "status set (read back): " + line(now)


def refresh(t, w, expect_lock):
    """Re-read after our own note. Adopt a newer lock only if owner and status are unchanged; else refuse."""
    now = t.wp(w["id"])
    if (text_of(now.get(OWNER)), now["_links"]["status"]["title"]) != (text_of(w.get(OWNER)), w["_links"]["status"]["title"]):
        raise Fail("CONFLICT: #%d changed while this command ran (owner/status). Evidence note already posted; no status change made. Now: %s" % (w["id"], line(now)), 3)
    return w if expect_lock is not None else now


def cmd_complete(t, a, session):
    w = t.resolve_item(a.id)
    if w["_links"]["status"]["title"] == "Accepted":
        return "already Accepted: " + line(w)
    guard(w, session, a.force)
    allowed = t.allowed_statuses(w)
    if allowed is not None and "Accepted" not in allowed:
        t.comment(a.id, "Ready for acceptance; evidence: " + a.evidence, session)
        now = refresh(t, w, None)  # display the current lock; the PATCH still enforces --expect-lock
        if now["_links"]["status"]["title"] != "In review" and "In review" in allowed:
            now = t.patch(now, status="In review", lock=a.expect_lock)
            try:
                allowed = t.allowed_statuses(now)  # the new state/lock can unlock the next transition
            except Fail as error:
                raise Fail("EVIDENCE RECORDED, NOT ACCEPTED: #%d is [In review]; form re-check failed: %s. Actual state after read back: %s. Do not re-run complete; check with `opwork show %d`." % (a.id, error, line(now), a.id), 7) from error
        if allowed is not None and "Accepted" not in allowed:
            raise Fail("EVIDENCE RECORDED, NOT ACCEPTED: Accepted is not allowed from the current state [%s]. Actual state after read back: %s. Allowed next statuses: %s. An authorized accepter may be needed." % (now["_links"]["status"]["title"], line(now), ", ".join(allowed) or "(none)"), 7)
        try:
            now = t.patch(now, status="Accepted")
        except Fail as error:
            if error.code == 3:
                raise Fail("EVIDENCE RECORDED: #%d was in [In review] after read back; acceptance conflicted. %s. Do not re-run complete; check with `opwork show %d`." % (a.id, error, a.id), 3) from error
            raise
    else:
        t.comment(a.id, "Completion evidence: " + a.evidence, session)  # first: a lost evidence note is never hidden by "already Accepted"
        now = t.patch(refresh(t, w, a.expect_lock), status="Accepted", lock=a.expect_lock)  # the lock may move if the note bumped it
    return "completed (read back): " + line(now)


def cmd_relate(t, a, session):
    rel, created = t.relate(a.src, a.dst, a.type)
    return "%s relation #%d %s #%d (read back)" % ("created" if created else "already present:", a.src, a.type, a.dst)


def safe_line(wp):
    try:
        return line(wp)
    except (KeyError, TypeError, AttributeError, ValueError):
        return "#%s %s" % (wp.get("id"), wp_url(wp.get("id")))


def read_back_problems(t, wp_id, key, want, state):
    """Read one item back by id and list where it differs from `want`, exactly: no normalization
    tolerance. want = {"subject": text, "markdown": {field: non-empty text}, "present": [fields],
    "type": href, "parent": href, optional "status": href}; the source key must be `key` and the
    project t.project. A failed read is UNCERTAIN (exit 6), naming the item and the key: nothing
    was confirmed. Values are never printed; links are printed as hrefs."""
    def unread(error):
        failure = Fail("UNCERTAIN: #%d (source key %r) %s, but reading it back failed (%s). Not confirmed; nothing more was written. Do NOT repeat the create; inspect with `show %d`." % (
            wp_id, key, state, type(error).__name__, wp_id), 6)
        failure.wp = wp_id
        raise failure from error

    try:
        now = t.wp(wp_id)
    except (t.unavailable, Fail) as error:
        unread(error)
    if not isinstance(now, dict) or positive_id(now.get("id")) != wp_id:
        raise identity_failure(wp_id, key, state)  # before any formatter or relation adopts another id
    try:
        project = t.get("/api/v3/projects/%s" % t.project)
    except (t.unavailable, Fail) as error:
        unread(error)
    problems = []
    got = now.get("subject") if isinstance(now.get("subject"), str) else ""
    if got != want["subject"]:
        problems.append("subject (%s)" % ("missing" if not got else "changed"))
    for field, text in want["markdown"].items():
        got = text_of(now.get(field))
        if got != text:
            problems.append("%s (%s)" % (FIELD_NAMES[field], "missing" if not got else "changed"))
    problems += ["%s (missing)" % FIELD_NAMES[field] for field in want["present"] if not text_of(now.get(field))]
    got = text_of(now.get(SOURCE_KEY))
    if got != key:
        problems.append("source key (%s)" % ("missing" if not got else "changed"))
    links = now.get("_links") if isinstance(now.get("_links"), dict) else {}
    def href(name):
        link = links.get(name)
        return link.get("href") if isinstance(link, dict) else None
    for name in ("type", "parent", "status"):
        if name in want and href(name) != want[name]:
            problems.append("%s (sent %s, read back %s)" % (name, want[name], href(name) or "none"))
    if href("project") not in ("/api/v3/projects/%s" % project.get("id"), "/api/v3/projects/%s" % t.project):
        problems.append("project (sent %s, read back %s)" % (t.project, href("project") or "none"))
    return now, problems


def not_confirmed(now, key, state, problems, label):
    """The failure for a create or reuse whose read back differs: exit 6, the item and the key named,
    nothing more written. run() keeps the intent pending with the item's ID."""
    item = positive_id(now.get("id")) if isinstance(now, dict) else None
    if item is None:
        return Fail("UNCERTAIN: (source key %r) %s, but its read back is not a confirmed item. Not confirmed; nothing more was written (no second create, no origin relation)." % (key, state), 6)
    failure = Fail("UNCERTAIN: #%d (source key %r) %s, but its read back does not match: %s. Not confirmed; nothing more was written (no second create, no origin relation). Do NOT repeat the create: inspect with `show %d` and correct the item with an update; a re-run then reuses #%d once its read back matches." % (
        item, key, state, "; ".join(problems), item, item), 6)
    failure.wp, failure.output = item, label + safe_line(now)
    return failure


def cmd_create(t, a, session):
    epic = t.resolve_item(a.epic)  # refuse a foreign epic before a scan, a print or a write
    existing = t.by_source_key(a.source_key)  # search first: the stable key is the identity
    if len(existing) == 1:  # reuse only an item whose read back shows what this run asks for
        found = positive_id(existing[0].get("id")) if isinstance(existing[0], dict) else None
        if found is None:
            raise unknown_locator(a.source_key, "already exists")  # before any by-id read or relation
        want = {"subject": a.subject, "markdown": {k: v for k, v in ((DESCRIPTION, a.description), (ACCEPT, a.acceptance), (CONSTRAINTS, a.constraints)) if v},
                "present": [PROVENANCE],  # it names the creating session, so a re-run checks it is there, not equal
                "type": "/api/v3/types/%d" % t.resolve("types", a.type), "parent": "/api/v3/work_packages/%d" % a.epic}  # no status: it may have moved on
        now, problems = read_back_problems(t, found, a.source_key, want, "already exists")
        if problems:
            raise not_confirmed(now, a.source_key, "already exists", problems, "REUSE refused, NOT confirmed: ")
        if not isinstance(now, dict) or positive_id(now.get("id")) != found:
            raise identity_failure(found, a.source_key, "already exists")
        out = ["REUSED, not created: " + line(now)]
        if a.origin:  # a re-run completes a relation that was lost
            t.relate(found, a.origin, "relates")
            out.append("related to #%d (read back)" % a.origin)
        return "\n".join(out)
    if existing:  # several items carry the key: listed, nothing written
        return "REUSED, not created: " + "; ".join(line(w) for w in existing)
    kind = a.type
    if epic["_links"]["type"]["title"] != PARENT_OF[kind]:
        raise Fail("Grammar: a %s goes under a %s, but #%d is a %s" % (kind, PARENT_OF[kind], a.epic, epic["_links"]["type"]["title"]))
    words = [x for x in a.subject.lower().split() if len(x) > 3]
    similar = t.scan([{"parent": {"operator": "=", "values": [str(a.epic)]}}, {"status": {"operator": "*", "values": []}}],
                     lambda w: bool(words) and sum(x in w["subject"].lower() for x in words) * 2 >= len(words))
    if similar and not a.confirm_new:
        raise Fail("POSSIBLE DUPLICATE under #%d:\n  %s\nReuse one, or repeat with --confirm-new if this is genuinely separate work." % (a.epic, "\n  ".join(line(w) for w in similar)), 4)
    payload = {"subject": a.subject, "description": {"raw": a.description or ""}, SOURCE_KEY: a.source_key,
               PROVENANCE: {"raw": with_origin("Created by <%s>%s as a follow-up. Not groomed or approved for execution." % (session, " from #%d" % a.origin if a.origin else ""))},
               "_links": {"type": {"href": "/api/v3/types/%d" % t.resolve("types", kind)}, "status": {"href": "/api/v3/statuses/%d" % t.resolve("statuses", "Ungroomed")},
                          "parent": {"href": "/api/v3/work_packages/%d" % a.epic}}}
    for field, value in ((REPOS, a.repos), (ACCEPT, a.acceptance), (CONSTRAINTS, a.constraints)):
        if value:
            payload[field] = {"raw": value} if field in MARKDOWN else value
    code, data, down = None, {}, None
    try:  # a create is never retried: on doubt, look by source key
        code, data = t.call("POST", "/api/v3/projects/%s/work_packages" % t.project, payload)
    except t.unavailable as error:
        down = error
    if code is not None and code >= 400:
        raise Fail("Create rejected HTTP %s: %s %s" % (code, data.get("message", ""), "; ".join(e.get("message", "") for e in data.get("_embedded", {}).get("errors", []))))
    locator = positive_id(data.get("id")) if isinstance(data, dict) else None  # before any fallible lookup
    try:
        made = t.by_source_key(a.source_key)
    except (t.unavailable, Fail) as error:
        if locator is None:  # no known id: the existing read-failure result, with nothing invented
            raise
        failure = Fail("UNCERTAIN: #%d (source key %r) was created, but reading it back failed (%s). Not confirmed; nothing more was written (no second create, no origin relation). Inspect with `show %d`." % (
            locator, a.source_key, type(error).__name__, locator), 6)
        failure.wp = locator
        failure.output = "NOT confirmed: #%d" % locator
        raise failure from error
    if down and not made and locator is None:
        raise down  # nothing was created; reported as tracker unavailable
    if len(made) > 1:  # a POST id must not choose among several source-key matches
        failure = Fail("UNCERTAIN: after the create, %d items carry source key %r. Do NOT repeat the create; inspect with `search --source-key`." % (len(made), a.source_key), 6)
        if locator is not None:
            failure.wp = locator  # the known response id stays on the intent; it does not select an item
        raise failure
    if locator is None:
        if len(made) != 1:  # no usable POST id: the existing single source-key fallback
            raise Fail("UNCERTAIN: after the create, %d items carry source key %r. Do NOT repeat the create; inspect with `search --source-key`." % (len(made), a.source_key), 6)
        found = positive_id(made[0].get("id")) if isinstance(made[0], dict) else None
        if found is None:
            raise unknown_locator(a.source_key, "was created")  # before any by-id read or relation
        locator = found
    # The locator's own read back must show the subject and every non-empty Markdown field exactly
    # as sent, and the parent, type, starting status, project and source key; only then is it
    # confirmed and related. A mismatch keeps this invocation's known id and writes nothing more.
    want = {"subject": a.subject, "markdown": {k: payload[k]["raw"] for k in MARKDOWN if k in payload and payload[k]["raw"]}, "present": [],
            "type": payload["_links"]["type"]["href"], "parent": payload["_links"]["parent"]["href"], "status": payload["_links"]["status"]["href"]}
    now, problems = read_back_problems(t, locator, a.source_key, want, "was created")
    if problems:
        raise not_confirmed(now, a.source_key, "was created", problems, "created, NOT confirmed: ")
    if not isinstance(now, dict) or positive_id(now.get("id")) != locator:
        raise identity_failure(locator, a.source_key, "was created")
    out = ["created (read back): " + line(now)]
    if a.origin:
        t.relate(locator, a.origin, "relates")
        out.append("related to #%d (read back)" % a.origin)
    return "\n".join(out)


# ---- tracker down: explicit local record, no daemon --------------------------------------

PENDING_KINDS = ("note", "structured_note", "intent")


def state_dir():
    """The private pending store: directories 0700, record files 0600."""
    path = os.path.join(os.environ.get("OPWORK_STATE_DIR") or os.path.expanduser("~/.local/state/opwork"), "pending")
    os.makedirs(os.path.dirname(path), mode=0o700, exist_ok=True)
    os.makedirs(path, mode=0o700, exist_ok=True)
    os.chmod(path, 0o700)
    return path


def write_record(path, record):
    """Atomic: a temp file in the same directory, then os.replace. A crash leaves the old record or none."""
    handle, temp = tempfile.mkstemp(prefix=".tmp-", suffix=".part", dir=os.path.dirname(path))
    try:
        with os.fdopen(handle, "w") as out:
            json.dump(record, out, indent=1)
            out.flush()
            os.fsync(out.fileno())
        os.chmod(temp, 0o600)
        os.replace(temp, path)
        directory = os.open(os.path.dirname(path), os.O_RDONLY)
        try:
            os.fsync(directory)  # the rename itself survives a crash
        finally:
            os.close(directory)
    except BaseException:
        with contextlib.suppress(OSError):
            os.unlink(temp)
        raise


def utc_now():
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def save_pending(kind, token=None, **fields):
    record = dict(fields, kind=kind, created=utc_now(), token=token or uuid.uuid4().hex[:12])
    path = os.path.join(state_dir(), "%d-%s.json" % (time.time() * 1000, record["token"]))
    try:
        write_record(path, record)
    except OSError as error:
        raise LocalWriteFail(record["token"], "the %s could not be saved locally" % kind, error, fields.get("wp")) from error
    return path, record


def posted_fields(error):
    """What an error says about a POST the server accepted (2xx): {post_status, activity_id}, else {}."""
    return dict(getattr(error, "posted", None) or {})


def record_problem(rec):
    """Why a pending record cannot be used, in fixed words (never its content), else None."""
    if not isinstance(rec, dict):
        return "not a JSON object"
    if rec.get("kind") not in PENDING_KINDS:
        return "unknown kind"
    if not isinstance(rec.get("token"), str) or not isinstance(rec.get("created"), str):
        return "missing token or created"
    if not isinstance(rec.get("post_started", ""), str):
        return "bad post_started"
    if rec["kind"] == "intent":
        if not isinstance(rec.get("argv"), list) or not all(isinstance(x, str) for x in rec["argv"]):
            return "bad argv"
    elif not isinstance(rec.get("wp"), int) or not isinstance(rec.get("session"), str) or not isinstance(rec.get("text"), str) \
            or not isinstance(rec.get("body") or "", str):
        return "missing wp, session or text"
    return None


def load_records():
    """([(name, path, record)], [(name, problem)]): a corrupt or unreadable record is reported, never fatal."""
    good, bad = [], []
    for name in sorted(os.listdir(state_dir())):
        if not name.endswith(".json"):  # also skips an interrupted write's temp file
            continue
        path = os.path.join(state_dir(), name)
        try:
            with open(path) as handle:
                rec = json.load(handle)
            problem = record_problem(rec)
        except (OSError, ValueError) as error:
            problem = "unreadable: %s" % type(error).__name__
        if problem:
            bad.append((name, problem))
        else:
            good.append((name, path, rec))
    return good, bad


def cmd_checkpoint(t, a, session):
    path, _ = save_pending("note", wp=a.id, session=session, text=a.text)
    return "checkpoint saved locally (NOT in OpenProject yet): %s\nRun `flush` when the tracker is reachable." % path


def cmd_pending(t, a, session):
    good, bad = load_records()
    rows = ["%s #%s %s token=%s%s %s" % (r["created"], r.get("wp", "-"), r["kind"], r["token"],
                                          " [POST accepted HTTP %s, read back unconfirmed]" % r["post_status"] if r.get("post_status") else
                                          " [POST started %s, outcome unknown]" % r["post_started"] if r.get("post_started") else "",
                                          r.get("text") or " ".join(r.get("argv", []))) for _, _, r in good]
    rows += ["corrupt record %s (%s); skipped, left in place" % item for item in bad]
    return "\n".join(rows) or "no pending records"


def flush_note(t, path, rec):
    """Post one saved note once, or confirm it already landed; remove the record only after a read back.
    A record whose POST was accepted (2xx) or was started (marker written before the POST) is never reposted:
    history is checked, else it needs manual review. A note stored under Tom is refused before any request."""
    refuse_tom(rec.get("session") or "")
    wp, token, structured, accepted, started = int(rec["wp"]), rec["token"], rec["kind"] == "structured_note", rec.get("post_status"), rec.get("post_started")
    if structured and not accepted and not started:
        w = t.wp(wp)
        guard(w, rec["session"], False)
        refresh(t, w, None)
    acts, complete = activity_page(t, wp)
    seen = any("opwork:note=" + token in text_of(x.get("comment")) for x in acts)
    if not seen:
        if accepted:
            raise Fail("needs manual review: the POST was accepted (HTTP %s, activity id %s) but note token %s is not in the history (%s). Never reposted automatically; check `show %d --history`" % (
                accepted, rec.get("activity_id") or "unknown", token, "complete" if complete else "incomplete", wp), 6)
        if started:
            raise Fail("needs manual review: a POST was started at %s but its outcome is unknown and note token %s is not in the history (%s). Never reposted automatically; check `show %d --history`" % (
                started, token, "complete" if complete else "incomplete", wp), 6)
        if not complete:
            raise Fail("Incomplete history; cannot safely deduplicate %s" % ("checkpoint" if structured else "note"), 6)
        if structured:
            created = utc_time(rec.get("created"))
            checkpoints = [x for x in acts if remote_checkpoint_candidate(x)]
            if not created or any(not utc_time(x.get("createdAt")) or utc_time(x.get("createdAt")) >= created for x in checkpoints):
                raise Fail("Checkpoint may be superseded by newer or unordered history; retained for manual review", 6)
        body = rec.get("body") or ("**[%s]** %s\n\n(opwork:note=%s)" % (rec["session"], rec["text"], token) if structured else
                                   "**[%s]** Deferred checkpoint (written %s during a tracker outage): %s\n\n(opwork:note=%s)" % (rec["session"], rec["created"], rec["text"], token))
        try:  # durable marker first: if the outcome of the POST is lost, the next flush must not repost
            write_record(path, dict(rec, post_started=utc_now()))
        except OSError as error:
            raise LocalWriteFail(token, "flush did not POST: the POST-started marker could not be written", error, wp) from error
        try:
            t.post_note(wp, body, token)
        except (Fail, t.unavailable) as error:
            posted = posted_fields(error)
            if getattr(error, "rejected", None):  # a clean 4xx created nothing: the next flush may post it again
                try:
                    write_record(path, rec)
                except OSError as write_error:  # the marker stays: manual review is the safe side
                    raise LocalWriteFail(token, "the POST was rejected (HTTP %s) but its POST-started marker could not be cleared" % error.rejected, write_error, wp) from write_error
            elif posted:  # remember the accepted POST so the next flush cannot repost it
                try:
                    write_record(path, dict(rec, post_started=utc_now(), **posted))
                except OSError as write_error:
                    raise LocalWriteFail(token, "the POST was accepted (HTTP %s) but the record could not be updated" % posted.get("post_status"), write_error, wp) from write_error
            raise
    try:
        os.remove(path)
    except OSError as error:
        raise LocalWriteFail(token, "the note is in the history but its record could not be removed", error, wp) from error
    return "flushed #%s (read back)" % rec["wp"]


def cmd_flush(t, a, session):
    records, corrupt = load_records()
    out = ["skipped corrupt record %s (%s); left in place" % item for item in corrupt]
    kept = []  # non-stopping retains; precedence 6 (manual/uncertain) > 3 (guard) > 1 (clean rejection)
    for index, (name, path, rec) in enumerate(records):
        if rec["kind"] == "intent":
            token = "; note token %s may have landed" % rec["token"] if rec.get("body") else ""
            out.append("kept %s for manual inspection (show/search before repeating%s): %s" % (name, token, " ".join(rec["argv"])))
            kept.append(6)
            continue
        try:
            out.append(flush_note(t, path, rec))
        except Fail as failure:
            out.append("kept %s: %s" % (name, failure))
            if isinstance(failure, LocalWriteFail):  # the local store is failing: stop, do not try more POSTs
                later = len(records) - index - 1
                if later:
                    out.append("%d later record(s) not attempted; run `flush` again once the local store works" % later)
                failure.output = "\n".join(out)
                raise failure
            kept.append(failure.code)
        except t.unavailable as down:
            out.append("UNCONFIRMED %s: tracker unavailable during flush (%s); record kept, note token %s may have landed; check `show %s --history` before repeating" % (name, down, rec["token"], rec["wp"]))
            later = len(records) - index - 1
            if later:
                out.append("%d later record(s) not attempted; run `flush` again when the tracker is back" % later)
            failure = Fail("TRACKER UNAVAILABLE: flush stopped at %s" % name, 5)
            failure.output = "\n".join(out)
            raise failure
    code = 0
    for item in (6, 3, 1):
        if item in kept:
            code = item
            break
    else:
        if kept:
            code = max(kept)
    if code:
        if code == 6:
            text = "flush kept %d record(s) for manual review (exit 6; precedence 6>3>1); see the lines above" % len(kept)
        else:
            text = "flush kept %d record(s) (exit %d; precedence 6>3>1); see the lines above" % (len(kept), code)
        failure = Fail(text, code)
        failure.output = "\n".join(out)
        raise failure
    return "\n".join(out) or "nothing pending"


def build_parser():
    p = argparse.ArgumentParser(prog="opwork", description=__doc__.split("\n\n")[0], epilog=(
        'Updates send only the fields given, with lockVersion. Formattable fields (description, acceptance, '
        'constraints, provenance) go out as {"raw": markdown}; for Tracker.patch, a null, empty or blank value '
        'is refused unless allow_clear names the field. groom changes description, acceptance and constraints '
        'from a file or stdin. order sets priority. Both read the item back. No other command changes a description.'))
    p.add_argument("--project", default=os.environ.get("OPWORK_PROJECT", PROJECT))
    sub = p.add_subparsers(dest="cmd", required=True)
    def add(name, fn, *args, **kw):
        s = sub.add_parser(name, help=kw.get("help"))
        for flags, opts in args:
            s.add_argument(*flags, **opts)
        s.set_defaults(fn=fn)
    wp = (("id",), {"type": int})
    lock = (("--expect-lock",), {"type": int, "help": "lockVersion you read earlier; stale = conflict"})
    force = (("--force",), {"action": "store_true", "help": "override a hold/ownership refusal (explicit authorization only)"})
    add("ping", cmd_ping, help="check the tracker, show the session identity")
    add("search", cmd_search, (("text",), {"nargs": "?"}), (("--status",), {}), (("--type",), {}), (("--parent",), {"type": int}), (("--source-key",), {}), (("--owner",), {}),
        (("--all",), {"action": "store_true", "help": "include closed"}), (("--page",), {"type": int, "default": 1}), (("--limit",), {"type": int, "default": 20}), help="search work items")
    add("checkins", cmd_checkins, (("--owner",), {}), (("--status",), {}), (("-o", "--output"), {"choices": ["json"], "required": True}), (("--page",), {"type": int, "default": 1}), (("--limit",), {"type": int, "default": 100}), help="bounded check-in view; owner filter applies to selected page, use has_more for global continuation")
    add("checkpoint-update", cmd_checkpoint_update, wp, (("--next-action",), {"required": True}), (("--check-after",), {"required": True}), (("--evidence",), {"required": True}), (("--last-verified",), {}), (("--handoff",), {}), (("--ack",), {"action": "store_true", "default": None}), (("--missing-ack",), {"dest": "ack", "action": "store_false"}), (("--stale",), {"action": "store_true", "default": None}), (("--blocked",), {"action": "store_true", "default": None}), (("--deployed",), {"action": "store_true", "default": None}), help="post attributed structured checkpoint")
    add("show", cmd_show, wp, (("--history",), {"action": "store_true"}), (("--relations",), {"action": "store_true"}),
        (("--full",), {"action": "store_true", "help": "no truncation of history text"}),
        (("--comments",), {"action": "store_true", "help": "include a bounded comment view"}),
        (("--comments-json",), {"action": "store_true", "help": argparse.SUPPRESS}),
        (("--comment-id",), {"type": int, "help": argparse.SUPPRESS}),
        (("--comment-limit",), {"type": int, "help": argparse.SUPPRESS}),
        (("--edit-state",), {"action": "store_true", "help": "machine-readable scoped item state and lock"}),
        (("--start-context",), {"action": "store_true", "help": "include bounded context with --edit-state"}),
        (("--output-limit",), {"type": int, "help": "byte budget for the comment view or start context"}),
        (("--handoff-json",), {"action": "store_true", "help": "bounded versioned handoff projection"}), help="read one item (read-only)")
    add("groom", cmd_groom, wp, (("--description",), {"help": "scope file path, or - for stdin"}), (("--acceptance",), {"help": "acceptance file path, or - for stdin"}),
        (("--constraints",), {"help": "constraints file path, or - for stdin"}), lock, help="edit scope, acceptance and constraints, then read the item back")
    add("order", cmd_order, wp, (("--priority",), {"required": True, "help": "priority name, for example High"}), lock, help="set what goes next, then read the item back")
    add("claim", cmd_claim, wp, (("--note",), {}), (("--assignee",), {"help": "also set the native assignee: me, or a user id available on the item"}), lock, force, help="set Execution owner to this session, In progress")
    add("restore-duet-claim", cmd_restore_duet_claim, wp, (("--owner",), {"required": True}),
        (("--status",), {"required": True}), lock, help="restore a checked Claude Duet claim after a refused start")
    add("comment", cmd_comment, wp, (("text",), {"help": "or - to read stdin"}), help="attributed progress note")
    add("status", cmd_status, wp, (("state",), {}), (("--note",), {}), lock, force, help="explicit status change")
    add("complete", cmd_complete, wp, (("--evidence",), {"required": True}), lock, force,
        (("--guard-json",), {"action": "store_true", "help": "emit a versioned JSON guard refusal on stderr; other results stay text"}), help="evidence comment, then Accepted")
    add("relate", cmd_relate, (("src",), {"type": int}), (("dst",), {"type": int}), (("--type",), {"default": "relates", "choices": RELATIONS}), help="link two items")
    add("create", cmd_create, (("--epic",), {"type": int, "required": True}), (("--subject",), {"required": True}), (("--source-key",), {"required": True, "help": "stable key, e.g. followup:97:topic"}),
        (("--origin",), {"type": int, "help": "originating Story (relates link)"}), (("--type",), {"default": "Story", "choices": list(PARENT_OF)}), (("--description",), {}), (("--repos",), {}),
        (("--acceptance",), {}), (("--constraints",), {}), (("--confirm-new",), {"action": "store_true"}), help="search-first follow-up, filed Ungroomed")
    add("checkpoint", cmd_checkpoint, wp, (("text",), {}), help="save a note locally (works offline)")
    add("pending", cmd_pending, help="list locally saved records")
    add("flush", cmd_flush, help="post saved notes to the tracker, with dedupe and read back")
    return p


# An applied or uncertain change keeps an intent. Comment keeps its own note.
UNCERTAIN_MUTATIONS = (cmd_claim, cmd_status, cmd_complete, cmd_create, cmd_relate, cmd_groom, cmd_order)
# A tracker outage during these is an unconfirmed mutation, never "the read failed".
UNAVAILABLE_MUTATIONS = (cmd_claim, cmd_comment, cmd_status, cmd_complete, cmd_create, cmd_relate, cmd_groom, cmd_order)


def attribution_to_retry(args, error):
    """The groom or order note to retry, as (token, original text, body), or None.

    The text is the sentence opwork wrote, never the path of a field file.
    """
    if args.fn not in (cmd_groom, cmd_order):
        return None
    body, token = getattr(error, "body", None), getattr(error, "token", None)
    if not isinstance(body, str) or not isinstance(token, str) or not token:
        return None
    retained = getattr(args, "retained", None)
    text = retained.get("note") if isinstance(retained, dict) else ""
    if not isinstance(text, str) or not text:
        text = body
    return token, text, body


def intent_spec(args, command_argv, error):
    """The pending intent. Groom stores field text; order stores the priority. Neither stores a temp path."""
    wp = getattr(args, "id", None) or getattr(error, "wp", None)
    retained = getattr(args, "retained", None)
    if args.fn is cmd_groom and isinstance(retained, dict):
        raw = retained.get("fields")
        fields = {k: v for k, v in raw.items() if isinstance(k, str) and isinstance(v, str)} if isinstance(raw, dict) else {}
        return {"wp": getattr(args, "id", None), "argv": ["groom", str(getattr(args, "id", ""))],
                "text": json.dumps(fields, sort_keys=True, ensure_ascii=False), "fields": fields}
    if args.fn is cmd_order and isinstance(retained, dict) and isinstance(retained.get("priority"), str):
        priority = retained["priority"]
        return {"wp": getattr(args, "id", None), "argv": ["order", str(getattr(args, "id", "")), "--priority", priority], "text": priority}
    return {"wp": wp, "argv": list(command_argv)}


def save_unconfirmed(args, session, command_argv, error):
    """Retain the mutation. A groom or order attribution note is stored so flush retries its original text."""
    note = attribution_to_retry(args, error)
    if note is not None:
        token, text, body = note
        save_pending("note", token, wp=getattr(args, "id", None), session=session, text=text, body=body, **posted_fields(error))
    # A fresh intent token when the note already uses the activity token, so the two records do not collide.
    token = None if note is not None else getattr(error, "token", None)
    path, _ = save_pending("intent", token, session=session, body=getattr(error, "body", None), **posted_fields(error), **intent_spec(args, command_argv, error))
    return path


def main(argv=None, tracker=None, unavailable=None):
    try:
        return run(argv, tracker, unavailable)
    except LocalWriteFail as failure:  # a pending record could not be written while handling an error
        print(failure, file=sys.stderr)
        return failure.code


def run(argv, tracker, unavailable):
    global LINK_PROJECT, LINK_BASE
    command_argv = list(sys.argv[1:] if argv is None else argv)
    args = build_parser().parse_args(command_argv)
    LINK_PROJECT = args.project
    if args.cmd == "checkins" and (args.page < 1 or not 1 <= args.limit <= 100):
        print("page must be positive and limit must be 1..100", file=sys.stderr)
        return 1
    session = session_id()
    if getattr(args, "text", None) == "-":
        args.text = sys.stdin.read() if args.fn is cmd_comment and duet_write(session) else sys.stdin.read().strip()
    if args.fn in (cmd_checkpoint, cmd_pending):
        tracker = None
    try:
        if args.cmd in WRITE_CMDS:
            refuse_tom(session)
            write_origin()  # a bad name is refused before the tracker is opened
        if args.fn not in (cmd_checkpoint, cmd_pending):  # these print no item lines; validate before any tracker object or request
            LINK_BASE = base_url()
        if tracker is None and args.fn not in (cmd_checkpoint, cmd_pending):
            api = load_api()
            tracker, unavailable = Tracker(api.request, api.ApiUnavailable, args.project), api.ApiUnavailable
        print(args.fn(tracker, args, session))
        return 0
    except Fail as failure:
        if isinstance(failure, GuardRefusal) and getattr(args, "guard_json", False):
            print(json.dumps(failure.signal, ensure_ascii=True), file=sys.stderr)
            return failure.code
        if getattr(failure, "output", None):
            print(failure.output)  # partial results (e.g. the notes flush had already recorded)
        print(failure, file=sys.stderr)  # the original failure first: a failing local save must not hide it
        if failure.code == 6 and args.fn in UNCERTAIN_MUTATIONS:
            try:
                path = save_unconfirmed(args, session, command_argv, failure)
            except LocalWriteFail as saving:
                print(saving, file=sys.stderr)
                return failure.code
            note = " The attribution note is retained for `flush` with its original text." if args.fn in (cmd_groom, cmd_order) else ""
            print("UNCONFIRMED: intent retained locally: %s.%s Inspect with `search`/`show` before repeating." % (path, note), file=sys.stderr)
        return failure.code
    except (unavailable or ()) as down:
        if args.fn is cmd_checkpoint_update and hasattr(down, "token"):
            print("TRACKER UNAVAILABLE: structured checkpoint queued locally; write is UNCONFIRMED and flush deduplicates by token.", file=sys.stderr)
            return 5
        if args.fn not in UNAVAILABLE_MUTATIONS:
            print("TRACKER UNAVAILABLE: %s. The read failed; authorized bounded work can continue." % down, file=sys.stderr)
            return 5
        print("TRACKER UNAVAILABLE: %s.\nWhether the write reached OpenProject is UNCONFIRMED." % down, file=sys.stderr)  # before the save: a failing save must not hide it
        try:
            if args.fn is cmd_comment:
                path, _ = save_pending("note", getattr(down, "token", None), wp=args.id, session=session, text=args.text, body=getattr(down, "body", None), **posted_fields(down))
                follow = "`flush` posts it unless it already landed (deduped by token); it never reposts a note whose POST was accepted."
            else:
                path = save_unconfirmed(args, session, command_argv, down)
                if args.fn in (cmd_groom, cmd_order):
                    follow = "`flush` retries the attribution note with the original text. The retained intent keeps that text, not a temporary file path. Re-run the command only if the change is missing."
                else:
                    follow = "When the tracker is back, `search`/`show` the item, then re-run the command only if the change is missing."
        except LocalWriteFail as saving:
            print(saving, file=sys.stderr)
            return 5  # the original failure's exit code
        print("Saved locally: %s\n%s\nAuthorized bounded work can continue." % (path, follow), file=sys.stderr)
        return 5


if __name__ == "__main__":
    sys.exit(main())
