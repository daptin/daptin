#!/usr/bin/env python3
"""Deterministic media action runner. Uses only Python's standard library."""
import argparse
import base64
import datetime
import hashlib
import json
import os
import sys
import time
import urllib.error
import urllib.request
import urllib.parse
import uuid


def request(method, path, body=None):
    url = os.environ["DAPTIN_URL"].rstrip("/") + path
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method, headers={
        "Authorization": "Bearer " + os.environ["DAPTIN_TOKEN"],
        "Content-Type": "application/json",
    })
    with urllib.request.urlopen(req, timeout=10) as response:
        payload = response.read(6 * 1024 * 1024 + 1)
        if len(payload) > 6 * 1024 * 1024:
            raise ValueError("response exceeds harness byte limit")
        return json.loads(payload) if payload else None


def wait_configuration(timeout, member):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        stats = request("GET", "/statistics")
        if stats["olric"].get("member") != member:
            raise RuntimeError("RTC configuration target changed; use a direct node URL")
        status = stats["rtc"]
        if status["state"] in ("rejected", "failed", "unavailable", "stopping"):
            raise RuntimeError("RTC configuration did not apply: " + json.dumps(status))
        if (status["state"] == "applied" and status["desired_revision"] == status["applied_revision"] and status["ready"]):
            return stats
        time.sleep(.2)
    raise TimeoutError("RTC configuration application timed out")


def receipt(value):
    if isinstance(value, dict):
        if value.get("ResponseType") == "media.job":
            return value["Attributes"]
        for child in value.values():
            found = receipt(child)
            if found:
                return found
    if isinstance(value, list):
        for child in value:
            found = receipt(child)
            if found:
                return found
    return None


def resources(table):
    """Walk the JSON:API catalogue without depending on a dashboard page size."""
    seen = set()
    for page in range(1, 101):
        params = {"page[number]": page, "page[size]": 50, "sort": "reference_id"}
        result = request("GET", "/api/" + table + "?" + urllib.parse.urlencode(params))
        for row in result["data"]:
            if row["id"] in seen:
                raise ValueError("duplicate record while paging " + table)
            seen.add(row["id"])
            yield row
        if len(seen) == result["links"]["total"]:
            return
        if not result["data"]:
            break
    raise ValueError("incomplete catalogue for " + table)


def provision(group, profile, apply, room=None, streams=(), channels=()):
    # Explicit group grants from server/auth/auth.go. Membership and row sharing
    # are separate administrator decisions, never implied by a table grant.
    peek, read, create, update, execute, refer = (1 << bit for bit in (14, 15, 16, 17, 19, 20))
    browse = peek | read | refer
    tables = {"rtc_room": browse | execute, "rtc_session": browse | create | execute}
    actions = [("rtc_room", "join"), ("rtc_session", "close")]
    if profile == "data":
        tables.update(rtc_chan=browse | execute, rtc_link=peek | read | create | execute,
                      rtc_file=peek | read | create | execute)
        actions.extend([("rtc_session", "bind"), ("rtc_link", "unbind"),
                        ("rtc_session", "send_file"), ("rtc_file", "cancel")])
    elif profile == "peer":
        tables["rtc_session"] |= update
        tables.update(rtc_peer=create, usergroup=refer)
        actions.extend(("rtc_session", op) for op in ("share", "connect", "disconnect"))
    else:
        tables["rtc_stream"] = browse
    if profile in ("presenter", "participant"):
        tables["rtc_room"] |= create
        tables["rtc_stream"] |= create | execute
        actions.append(("rtc_session", "publish"))
    if profile == "participant":
        tables["rtc_stream"] |= update  # Publication controls still require row permission.
        actions.extend(("rtc_stream", op) for op in ("mute", "unmute", "unpublish"))
    if profile in ("viewer", "participant"):
        tables["rtc_sub"] = browse | create | execute
        actions.extend([("rtc_session", "subscribe"), ("rtc_sub", "quality"),
                        ("rtc_sub", "unsubscribe")])

    request("GET", "/statistics")  # administrator-only preflight
    target = request("GET", "/api/usergroup/" + group)["data"]
    worlds = {row["attributes"]["table_name"]: row["id"] for row in resources("world")}
    catalogue = {(row["attributes"]["world_id"], row["attributes"]["action_name"]): row["id"]
                 for row in resources("action")}
    expected = [("world", worlds[name], name, mask) for name, mask in tables.items()]
    expected += [("action", catalogue[worlds[table], name], table + "." + name, execute)
                 for table, name in actions]
    if room:
        request("GET", "/api/rtc_room/" + room)
        expected.append(("rtc_room", room, "room/" + room, browse | execute))
        for ref in dict.fromkeys(channels):
            row = request("GET", "/api/rtc_chan/" + ref)["data"]["attributes"]
            if row["rtc_room_id"] != room:
                raise ValueError("channel belongs to another room")
            expected.append(("rtc_chan", ref, "channel/" + ref, browse | execute))
        for ref in dict.fromkeys(streams):
            row = request("GET", "/api/rtc_stream/" + ref)["data"]["attributes"]
            if row["rtc_room_id"] != room:
                raise ValueError("stream belongs to another room")
            expected.append(("rtc_stream", ref, "stream/" + ref, browse))
    missing = []
    for table, ref, label, mask in expected:
        grants = resources(table + "/" + ref + "/usergroup_id")
        existing = next((int(row["attributes"]["permission"]) for row in grants
                         if row["attributes"]["relation_reference_id"] == group), None)
        if existing is None:
            missing.append((table, ref, label, mask))
        elif existing & mask != mask:
            raise ValueError("review existing incomplete grant for " + label)
    if apply:
        for table, ref, label, mask in missing:
            request("POST", "/api/" + table + "/" + ref + "/relationships/usergroup_id",
                    {"data": [{"type": "usergroup", "id": group, "attributes": {"permission": mask}}]})
    return {"group": group, "name": target["attributes"]["name"], "profile": profile,
            "applied": apply, "changes": {label: mask for _, _, label, mask in missing}}


def inspection(row, stream):
    """Verify the committed frame without copying the private attachment to logs."""
    if row["operation"] != "observe" or row["state"] != "completed" or row["rtc_stream_id"] != stream:
        raise ValueError("expected a completed observation of this stream")
    result = row["result"]
    evidence = result["evidence"]
    if (evidence["rtc_stream_id"] != stream or evidence["clock"] != "server_observation"
            or not evidence["track_id"] or not evidence["rtc_session_id"]):
        raise ValueError("observation source mismatch")
    frame, = result["file"]
    prefix = "data:image/jpeg;base64,"
    if frame["type"] != "image/jpeg" or not frame["file"].startswith(prefix):
        raise ValueError("expected JPEG evidence")
    data = base64.b64decode(frame["file"][len(prefix):], validate=True)
    if not data.startswith(b"\xff\xd8") or not data.endswith(b"\xff\xd9") or len(data) != frame["size"]:
        raise ValueError("invalid JPEG evidence")
    return {"evidence": evidence, "jpeg_sha256": hashlib.sha256(data).hexdigest(),
            "vision_model": result["vision_model"], "decision_model": result["decision_model"]}


def assert_decision(answer, args):
    if not isinstance(answer, dict):
        raise ValueError("expected a typed answer")
    if args.choice is not None:
        if answer.get("type") != "choice" or answer.get("choice") != args.choice:
            raise ValueError("decision choice assertion failed")
        return answer["choice"]
    value = answer.get("noul")
    if answer.get("type") != "noul" or type(value) not in (int, float) or not 0 <= value <= 1:
        raise ValueError("expected a typed noul probability")
    if ((args.min_noul is not None and value < args.min_noul)
            or (args.max_noul is not None and value > args.max_noul)):
        raise ValueError("decision probability assertion failed")
    return value


def require_later(before, after):
    def timestamp(evidence):
        return datetime.datetime.fromisoformat(evidence["observed_at"].replace("Z", "+00:00"))
    if (any(before[key] != after[key] for key in ("rtc_stream_id", "rtc_session_id", "track_id"))
            or timestamp(after) <= timestamp(before)
            or (before["ssrc"], before["rtp_start"]) == (after["ssrc"], after["rtp_start"])):
        raise ValueError("expected a later frame from the same publication")


def transcript(document, timeout, expected):
    """Find the exchange's committed result without submitting another action."""
    query = [{"column": "document_id", "operator": "eq", "value": document}]
    path = "/api/media_job?" + urllib.parse.urlencode({"query": json.dumps(query), "page[size]": 2})
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        rows = request("GET", path)["data"]
        if len(rows) > 1:
            raise ValueError("multiple jobs for document; review individual job references")
        if rows:
            row = rows[0]["attributes"]
            if row.get("document_id") != document or row.get("operation") != "transcribe":
                raise ValueError("unexpected transcript source")
            if row["state"] != "pending":
                result = row.get("result") or {}
                evidence = result.get("evidence") or {}
                text = result.get("text")
                if (row["state"] != "completed" or result.get("final") is not True
                        or evidence.get("document_id") != document or row.get("source_version") is None
                        or evidence.get("source_version") != row["source_version"]
                        or not isinstance(text, str) or not text.strip()):
                    raise ValueError("expected a completed transcript with document evidence and readable text")
                if expected and expected not in text:
                    raise ValueError("transcript text assertion failed")
                return {"reference_id": rows[0]["id"], "state": row["state"], "evidence": evidence,
                        "model": result["model"], "characters": len(text)}
        time.sleep(0.5)
    raise TimeoutError("no completed transcript visible; check the exchange and access grants")


def caption_updates(row, cursor):
    if row["operation"] != "captions":
        raise ValueError("follow requires a live caption job")
    timeline = (row.get("result") or {}).get("segments", [])
    updates = []
    for index, item in enumerate(timeline):
        if item["sequence"] != index:
            raise ValueError("unexpected caption sequence")
        if item["state"] == "provisional":
            if item["final"] is not False or item["revision"] != 0 or index != len(timeline)-1:
                raise ValueError("unexpected provisional caption")
            break
        if item["final"] is not True or item["revision"] != 1:
            raise ValueError("unexpected caption revision")
        if item["state"] == "gap":
            if not item.get("gap") or item.get("text"):
                raise ValueError("invalid caption gap")
        elif (item["state"] != "final" or not isinstance(item.get("text"), str)
              or item["evidence"]["rtc_stream_id"] != row["rtc_stream_id"]):
            raise ValueError("invalid caption or source")
        if index > cursor:
            updates.append(item)
    return updates


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    grants = commands.add_parser("provision", help="preview RTC grants for a dedicated group")
    grants.add_argument("profile", choices=["presenter", "viewer", "participant", "data", "peer"])
    grants.add_argument("group", type=uuid.UUID, help="existing usergroup reference")
    grants.add_argument("--room", type=uuid.UUID, help="share this room with the selected group")
    grants.add_argument("--channel", type=uuid.UUID, action="append", default=[], help="share a data channel in that room")
    grants.add_argument("--stream", type=uuid.UUID, action="append", default=[], help="share a stream in that room")
    grants.add_argument("--apply", action="store_true", help="add missing grants")
    config = commands.add_parser("config", help="inspect or replace administrator-managed rtc.config")
    config.add_argument("--check", action="store_true", help="require enabled, applied and ready; print only status")
    config.add_argument("--timeout",type=float,default=30,help="seconds to wait for saved settings to apply locally")
    config.add_argument("--file", help="complete rtc.config JSON file; omitted for readback")
    node_input = config.add_mutually_exclusive_group()
    node_input.add_argument("--node-file", help="this member's RTC override JSON (including endpoint and enabled)")
    node_input.add_argument("--endpoint", help="advertised HTTP(S) origin of this node")
    inspect = commands.add_parser("inspect", help="assert a typed answer on an observed video publication")
    inspect.add_argument("source", type=uuid.UUID)
    inspect.add_argument("request_id")
    inspect.add_argument("--question", required=True)
    expected = inspect.add_mutually_exclusive_group(required=True)
    expected.add_argument("--choice")
    expected.add_argument("--min-noul", type=float)
    expected.add_argument("--max-noul", type=float)
    inspect.add_argument("--after", type=uuid.UUID, help="require a newer frame than this observation job")
    inspect.add_argument("--timeout", type=float, default=90)
    saved = commands.add_parser("transcript", help="verify an automatic transcript without submitting work")
    saved.add_argument("document", type=uuid.UUID)
    saved.add_argument("--timeout", type=float, default=90)
    saved.add_argument("--contains")
    run = commands.add_parser("run")
    run.add_argument("table", choices=["rtc_session", "rtc_stream", "document"])
    run.add_argument("operation", choices=["snapshot", "observe", "transcribe", "captions", "record"])
    run.add_argument("source")
    run.add_argument("request_id", help="stable across retries of the same source version")
    run.add_argument("--timeout", type=float, default=90)
    run.add_argument("--contains", help="assert text is present in the committed JSON result")
    run.add_argument("--segments", type=int, default=2, help="committed live caption segments to wait for")
    run.add_argument("--after-sequence", type=int, default=-1)
    follow = commands.add_parser("follow")
    follow.add_argument("job")
    follow.add_argument("--segments", type=int, default=2)
    follow.add_argument("--after-sequence", type=int, default=-1)
    follow.add_argument("--timeout", type=float, default=90)
    follow.add_argument("--contains")
    control = commands.add_parser("rtc")
    control.add_argument("table", choices=["rtc_room", "rtc_session", "rtc_stream", "rtc_sub", "rtc_link", "rtc_file", "rtc_src"])
    control.add_argument("action", choices=["join", "publish", "subscribe", "mute", "unmute", "unpublish", "unsubscribe", "quality", "kick", "close", "bind", "unbind", "send_file", "cancel", "start", "stop", "connect", "disconnect", "share"])
    control.add_argument("source")
    control.add_argument("--attributes", default="{}", help="JSON action inputs")
    stop = commands.add_parser("stop")
    stop.add_argument("job")
    cancel = commands.add_parser("cancel")
    cancel.add_argument("job")
    args = parser.parse_args()
    if args.command == "provision":
        if args.channel and (not args.room or args.profile != "data"):
            parser.error("channel grants require data and --room")
        if (args.stream and (not args.room or args.profile not in ("viewer", "participant"))) or (args.room and args.profile == "presenter"):
            parser.error("room and stream grants require viewer or participant and --room")
        print(json.dumps(provision(str(args.group), args.profile, args.apply,
                                   str(args.room) if args.room else None, map(str, args.stream), map(str, args.channel))))
        return
    if args.command == "config":
        writing = args.file or args.node_file or args.endpoint is not None
        if args.check and writing:
            parser.error("--check is read-only")
        stats = request("GET", "/statistics")
        member = stats["olric"].get("member")
        if not member:
            raise ValueError("local Olric member unavailable")
        node_path = "/_config/backend/" + urllib.parse.quote("rtc.node." + member, safe="")
        def read_config(path):
            try:
                return request("GET", path) or {}
            except urllib.error.HTTPError as error:
                if error.code != 404:
                    raise
                return {}
        for path, file in [("/_config/backend/rtc.config", args.file), (node_path, args.node_file)]:
            if file:
                with open(file, encoding="utf-8") as source:
                    value = json.load(source)
                if not isinstance(value, dict):
                    raise ValueError("configuration must be a JSON object")
                request("POST", path, value)
        if args.endpoint is not None:
            value = read_config(node_path)
            value["endpoint"] = args.endpoint
            request("POST", node_path, value)
        stats = wait_configuration(args.timeout, member) if (args.check or writing) else request("GET", "/statistics")
        if stats["olric"].get("member") != member:
            raise RuntimeError("RTC configuration target changed; use a direct node URL")
        if args.check:
            if stats["rtc"]["enabled"] is not True:
                raise ValueError("RTC is disabled")
            print(json.dumps({"member": member, "status": stats["rtc"]}))
            return
        print(json.dumps({"config": read_config("/_config/backend/rtc.config"), "node": read_config(node_path),
                          "member": member, "members": stats["olric"].get("members", []), "status": stats["rtc"]}))
        return
    if args.command in ("cancel", "stop"):
        value = receipt(request("POST", "/action/media_job/" + args.command, {
            "attributes": {"media_job_id": args.job}}))
        print(json.dumps(value))
        return
    if args.command == "rtc":
        values = json.loads(args.attributes)
        values[args.table + "_id"] = args.source
        print(json.dumps({"responses": request("POST", "/action/" + args.table + "/" + args.action, {"attributes": values})}))
        return
    if args.command == "transcript":
        print(json.dumps(transcript(str(args.document), args.timeout, args.contains)))
        return
    if args.command == "inspect":
        if not args.question.strip() or (args.choice is not None and not args.choice.strip()):
            parser.error("question and choice must be nonempty")
        if any(n is not None and not 0 <= n <= 1 for n in (args.min_noul, args.max_noul)):
            parser.error("noul thresholds must be between 0 and 1")
        args.table, args.operation, args.source = "rtc_stream", "observe", str(args.source)
        if args.after:
            previous = request("GET", "/api/media_job/" + str(args.after))["data"]["attributes"]
            args.before = inspection(previous, args.source)["evidence"]
    elif not -1 <= args.after_sequence < 128:
        parser.error("after-sequence must be between -1 and 127")
    elif not 1 <= args.segments <= 128:
        parser.error("segments must be between 1 and 128")
    if args.command == "follow":
        observe(args.job, args, True)
        return
    if args.operation == "record" and args.table != "rtc_session":
        parser.error("record requires rtc_session")
    if args.operation == "captions" and args.table != "rtc_stream":
        parser.error("captions require rtc_stream")
    if args.table == "document" and args.operation != "transcribe":
        parser.error("document supports transcribe")
    submitted = receipt(request("POST", "/action/" + args.table + "/" + args.operation, {
        "attributes": {args.table + "_id": args.source, "request_id": args.request_id}}))
    if not submitted:
        raise ValueError("action returned no media.job receipt")
    job = submitted["reference_id"]
    observe(job, args, args.operation == "captions")


def observe(job, args, captions):
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline:
        row = request("GET", "/api/media_job/" + job)["data"]["attributes"]
        result = row.get("result")
        enough = False
        if captions:
            segments = caption_updates(row, args.after_sequence)
            enough = len(segments) >= args.segments
            result = {**(result or {}), "segments": segments,
                      "cursor": max((item["sequence"] for item in segments), default=args.after_sequence)}
        if row["state"] != "pending" or enough:
            if args.command == "inspect":
                summary = inspection(row, args.source)
                if args.after:
                    require_later(args.before, summary["evidence"])
                answer = result["answers"][args.question]
                value = assert_decision(answer, args)
                print(json.dumps({"reference_id": job, "state": row["state"], **summary,
                                  "question": args.question, "type": answer["type"], "value": value}))
                return
            report = {"reference_id": job, "state": row["state"], "result": result,
                      "error": row.get("error")}
            print(json.dumps(report))
            if row["state"] == "failed" or (not captions and row["state"] != "completed"):
                raise ValueError("media job did not complete successfully")
            if captions and not enough:
                raise ValueError("caption job ended before the requested segment count")
            if args.contains:
                if captions:
                    matched = any(args.contains in item["text"] for item in segments if item["state"] == "final")
                elif row["operation"] == "transcribe":
                    matched = args.contains in result["text"]
                else:
                    matched = args.contains in json.dumps(result)
                if not matched:
                    raise ValueError("committed media result failed the expected-text assertion")
            return
        time.sleep(0.25)
    raise TimeoutError("job " + job + " is still pending; poll again or cancel it")


if __name__ == "__main__":
    try:
        main()
    except (KeyError, ValueError, RuntimeError, TimeoutError, urllib.error.URLError) as error:
        print(str(error), file=sys.stderr)
        sys.exit(1)
