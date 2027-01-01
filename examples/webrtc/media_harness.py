#!/usr/bin/env python3
"""Deterministic media action runner. Uses only Python's standard library."""
import argparse
import json
import os
import sys
import time
import urllib.error
import urllib.request
import urllib.parse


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


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    config = commands.add_parser("config", help="inspect or replace administrator-managed rtc.config")
    config.add_argument("--timeout",type=float,default=30,help="seconds to wait for saved settings to apply locally")
    config.add_argument("--file", help="complete rtc.config JSON file; omitted for readback")
    node_input = config.add_mutually_exclusive_group()
    node_input.add_argument("--node-file", help="this member's RTC override JSON (including endpoint and enabled)")
    node_input.add_argument("--endpoint", help="advertised HTTP(S) origin of this node")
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
    if args.command == "config":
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
        stats = wait_configuration(args.timeout, member) if (args.file or args.node_file or args.endpoint is not None) else request("GET", "/statistics")
        if stats["olric"].get("member") != member:
            raise RuntimeError("RTC configuration target changed; use a direct node URL")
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
    if not 1 <= args.segments <= 128:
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
            if row["operation"] != "captions":
                raise ValueError("follow requires a live caption job")
            segments = [item for item in (result or {}).get("segments", [])
                        if item.get("final") and item["sequence"] > args.after_sequence]
            enough = len(segments) >= args.segments
            result = {**(result or {}), "segments": segments,
                      "cursor": max((item["sequence"] for item in segments), default=args.after_sequence)}
        if row["state"] != "pending" or enough:
            report = {"reference_id": job, "state": row["state"], "result": result,
                      "error": row.get("error")}
            print(json.dumps(report))
            if row["state"] == "failed" or (not captions and row["state"] != "completed"):
                raise ValueError("media job did not complete successfully")
            if args.contains and args.contains not in json.dumps(result):
                raise ValueError("committed media result failed the expected-text assertion")
            return
        time.sleep(0.25)
    raise TimeoutError("job " + job + " is still pending; poll again or cancel it")


if __name__ == "__main__":
    try:
        main()
    except (KeyError, ValueError, TimeoutError, urllib.error.URLError) as error:
        print(str(error), file=sys.stderr)
        sys.exit(1)
