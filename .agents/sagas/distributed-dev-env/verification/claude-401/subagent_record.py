#!/usr/bin/env python3
"""Capture the fixed fields used by the passive subagent record."""

import argparse
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import shutil

from observe import objects
from run import Scenario, content, tool, tool_result_text
from runner import VERSION, preflight

ERROR = "Agent terminated early due to an API error"
AUTH = "API Error: 401"
FIXED_ERROR = ERROR + ": Failed to authenticate. " + AUTH


class RecordScenario(Scenario):
    def _conversation(self, *args):
        # Use streaming input to collect notifications from the same parent.
        # Disable the optional SendMessage turn.
        self.resume = False
        turns = super()._conversation(*args)
        self.capture = self.scrub()
        return turns

    def _spawn_agents(self):
        if self.name != "explore":
            return super()._spawn_agents()
        return [tool("Agent", "agent_one", description="Fixture worker one",
                     subagent_type="Explore", prompt="fixture:worker-one",
                     run_in_background=False)]

    def script(self, server, request, token):
        if self.name == "explore" and any(
            row["role"] == "user" and "fixture:worker-one" in str(row["content"])
            for row in request.get("messages", [])
        ):
            with server.lock:
                if server.cut is None:
                    server.cut = server.elapsed()
                server.rows.append({"thread": "one", "status": 401})
            return 401, []
        return super().script(server, request, token)

    def scrub(self):
        files = sorted(self.config.glob("projects/*/*/subagents/agent-*.jsonl"))
        parent, = self.config.glob("projects/*/*.jsonl")
        ids = {path.stem.removeprefix("agent-"): f"a{i + 1:016x}"
               for i, path in enumerate(files)}
        rows = {path: [row for row in objects(path)
                       if row["type"] in ("user", "assistant")]
                for path in [parent, *files]}
        origin = min(datetime.fromisoformat(row["timestamp"])
                     for entries in rows.values() for row in entries)
        base = datetime(2026, 1, 1, tzinfo=timezone.utc) + timedelta(seconds=10)
        entry_ids = {row["uuid"]: f"00000000-0000-4000-8000-{i + 1:012x}"
                     for i, row in enumerate(row for entries in rows.values() for row in entries)}

        def scrub_row(row):
            out = {k: row[k] for k in ("type", "isSidechain", "isApiErrorMessage",
                                       "apiErrorStatus", "error") if k in row}
            stamp = base + (datetime.fromisoformat(row["timestamp"]) - origin)
            out["timestamp"] = stamp.isoformat(timespec="milliseconds").replace("+00:00", "Z")
            out["uuid"] = entry_ids[row["uuid"]]
            if row.get("cwd"):
                out["cwd"] = "/fixture/work/shared"
            if row.get("agentId") in ids:
                out["agentId"] = ids[row["agentId"]]
            msg = row.get("message", {})
            message = {k: msg[k] for k in ("model", "usage") if k in msg}
            blocks = []
            for block in content(msg):
                kind = block["type"]
                if kind == "tool_use":
                    blocks.append({k: block[k] for k in ("type", "id", "name")})
                elif kind == "tool_result":
                    item = {k: block[k] for k in ("type", "is_error", "tool_use_id") if k in block}
                    body = tool_result_text(block)
                    if body.startswith(ERROR) and AUTH in body:
                        assert not any(ident in body for ident in ids)
                        assert body.startswith(FIXED_ERROR)
                        item["content"] = FIXED_ERROR
                        result = row["toolUseResult"]
                        assert result.startswith("Error: " + FIXED_ERROR)
                        assert not any(ident in result for ident in ids)
                        out["toolUseResult"] = "Error: " + FIXED_ERROR
                    blocks.append(item)
                elif kind == "text":
                    text = block.get("text", "")
                    if "<status>failed</status>" in text:
                        named = next(ids[ident] for ident in ids if ident in text)
                        blocks.append({"type": "text", "text": "<task-notification>"
                                       f"<task-id>{named}</task-id><status>failed</status>"
                                       f"<result>{FIXED_ERROR}</result></task-notification>"})
                    else:
                        blocks.append({"type": "text"})
            message["content"] = blocks
            out["message"] = message
            result = row.get("toolUseResult")
            if isinstance(result, dict) and result.get("agentId") in ids:
                out["toolUseResult"] = {"isAsync": result["isAsync"], "status": result["status"],
                                        "agentId": ids[result["agentId"]]}
            return out

        children = {}
        for path in files:
            metadata = json.loads(path.with_suffix(".meta.json").read_text())
            children[ids[path.stem.removeprefix("agent-")]] = {
                "metadata": {k: metadata[k] for k in ("agentType", "toolUseId", "finished")},
                "rows": [scrub_row(row) for row in rows[path]],
            }
        return {"parent": [scrub_row(row) for row in rows[parent]], "children": children}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    cli = shutil.which("claude")
    if not cli:
        parser.error(f"Claude Code {VERSION} must be installed")
    preflight(cli)
    three = RecordScenario("three", target="subagent", count=3, background=True, resume=True)
    explore = RecordScenario("explore", target="subagent", resume=True,
                             settings={"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": "1"})
    for trial, count in ((three, 3), (explore, 1)):
        trial.run(cli)
        children = trial.capture["children"]
        assert len(children) == count
        assert all(child["rows"][-1].get("apiErrorStatus") == 401 for child in children.values())
    assert any(row.get("toolUseResult") == "Error: " + FIXED_ERROR for row in explore.capture["parent"])
    args.output.write_text(json.dumps({"version": VERSION, "three": three.capture,
                                       "explore": explore.capture}, indent=2) + "\n")


if __name__ == "__main__":
    main()
