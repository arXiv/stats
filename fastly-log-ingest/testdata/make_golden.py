"""Run the Python converter from arxiv-base over fixtures.jsonl and write golden.jsonl.

The Go tests compare against golden.jsonl. Each line is the entry the Python would write, or
null for a message it skips.

Usage, with the arxiv-base virtualenv:
    ARXIV_BASE=~/workspace/base ~/workspace/base/.venv/bin/python make_golden.py
"""

import base64
import json
import os
import sys
from pathlib import Path
from types import SimpleNamespace

os.environ["PROJECT_ID"] = "test-project"
sys.path.insert(0, os.path.expanduser(os.environ["ARXIV_BASE"]))

from arxiv.ops.fastly_log_ingest.app import to_gcp_log_item  # noqa: E402

HERE = Path(__file__).parent


def golden(data: bytes) -> dict | None:
    payload, fields = to_gcp_log_item(SimpleNamespace(data=data))
    if not (payload and fields):  # the same test as in log_to_gcp()
        return None
    return {
        "payload": payload,
        "severity": fields["severity"],
        "timestamp": fields["timestamp"].timestamp(),
        "resource_type": fields["resource"].type,
        "resource_labels": fields["resource"].labels,
    }


with (HERE / "fixtures.jsonl").open() as fixtures, (HERE / "golden.jsonl").open("w") as out:
    for line in fixtures:
        fixture = json.loads(line)
        entry = golden(base64.b64decode(fixture["data_b64"]))
        out.write(json.dumps({"name": fixture["name"], "entry": entry}) + "\n")
