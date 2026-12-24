#!/usr/bin/env python3
"""Summarize local fixture hooks and sidechain journals without copying messages."""

import json
import os
from pathlib import Path
import struct
import sys

class CredentialWatch:
    """Count IN_ACCESS events for the scratch credential since the last request."""

    def __init__(self, config):
        from loopback import LIBC, checked

        self.fd = checked(LIBC.inotify_init1(os.O_NONBLOCK | os.O_CLOEXEC))
        try:
            checked(LIBC.inotify_add_watch(self.fd, os.fsencode(config), 0x00000001))
        except OSError:
            self.close()
            raise

    def accesses(self):
        count = 0
        while True:
            try:
                events = os.read(self.fd, 8192)
            except BlockingIOError:
                return count
            offset = 0
            while offset < len(events):
                _, mask, _, size = struct.unpack_from("=iIII", events, offset)
                offset += 16
                filename = events[offset:offset + size].rstrip(b"\x00")
                count += int(mask & 0x00000001 != 0 and filename == b".credentials.json")
                offset += size

    def close(self):
        os.close(self.fd)


ERROR_FIELDS = {
    "apiErrorStatus", "apiErrorType", "error", "errorCode", "errorType",
    "failedResponseHadNoToolCall", "isApiErrorMessage",
    "isSidechain", "is_error", "status", "statusCode",
}
ERROR_VALUES = {401, "401", "authentication_error", "authentication_failed",
                "api_error", "unknown", True, False, None, "failed", "completed"}


def selected_errors(value):
    return {key: val for key, val in value.items()
            if key in ERROR_FIELDS and isinstance(val, (str, bool, int, type(None)))
            and val in ERROR_VALUES}


def summarize_hook(value):
    fields = selected_errors(value)
    if "last_assistant_message" in value:
        message = str(value["last_assistant_message"])
        fields["last_assistant_message_has_fixture_error"] = "OAuth token revoked" in message
        fields["last_assistant_message_has_fixture_done"] = "fixture:done" in message
    if "error_details" in value:
        fields["error_details_has_401"] = "401" in str(value["error_details"])
        fields["error_details_has_fixture_error"] = (
            "OAuth token revoked" in str(value["error_details"])
        )
    return {
        "event": value["hook_event_name"],
        "keys": sorted(value),
        "errors": fields,
        "scope": "subagent" if value.get("agent_id") else "main",
    }


def objects(path):
    if path.exists():
        for line in path.read_text().splitlines():
            try:
                yield json.loads(line)
            except json.JSONDecodeError:
                continue  # A running CLI can be appending the final line.


def summarize_transcripts(config):
    result = []
    for path in sorted(config.glob("projects/*/*/subagents/agent-*.jsonl")):
        kinds = {}
        for item in objects(path):
            label = item.get("type")
            message = item.get("message", {})
            if not isinstance(message, dict):
                message = {}
            errors = {**selected_errors(item), **selected_errors(message)}
            if label == "assistant" and errors.get("isApiErrorMessage"):
                label = "assistant with API error"
            elif label == "assistant" and any(
                    block.get("type") == "tool_use" for block in message.get("content", [])
                    if isinstance(block, dict)):
                label = "assistant with tool use"
            if label not in {"user", "assistant", "assistant with API error",
                             "assistant with tool use", "system", "progress"}:
                label = "other"
            row = kinds.setdefault(label, {"keys": set(), "message_keys": set(),
                                           "errors": [], "count": 0})
            row["keys"].update(item)
            row["message_keys"].update(message)
            if errors and errors not in row["errors"]:
                row["errors"].append(errors)
            row["count"] += 1
        for row in kinds.values():
            row["keys"] = sorted(row["keys"])
            row["message_keys"] = sorted(row["message_keys"])
        meta = path.with_suffix(".meta.json")
        metadata = json.loads(meta.read_text()) if meta.exists() else {}
        result.append({"jsonl": kinds, "meta_keys": sorted(metadata),
                       "meta_errors": selected_errors(metadata)})
    return result


if __name__ == "__main__":
    summary = summarize_hook(json.load(sys.stdin))
    with Path(sys.argv[1]).open("a") as target:
        target.write(json.dumps(summary) + "\n")
