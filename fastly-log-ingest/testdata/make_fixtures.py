"""Build fixtures.jsonl from the raw capture in ../.fixtures-raw/messages.jsonl.

This repo is public. The output is synthetic: every value that could identify a reader, a
paper or a server is made up. Values are copied from the capture only for the fields in
COPIED, and for host, path and backend only when they are on an allowlist here.

Usage: python3 make_fixtures.py    (standard library only)
"""

import base64
import json
import random
import re
from pathlib import Path

HERE = Path(__file__).parent
RAW = HERE.parent / ".fixtures-raw" / "messages.jsonl"
OUT = HERE / "fixtures.jsonl"
MAX_CHARS = 2048  # the Python's MAX_BYTES_PER_VALUE, which counts characters

COPIED = {"method", "protocol", "state", "status", "reason", "fastly_is_edge", "ttfb"}
HOSTS = {"arxiv.org", "export.arxiv.org", "static.arxiv.org", "rss.arxiv.org", "oaipmh.arxiv.org"}
SECTIONS = {"pdf", "abs", "html", "src", "e-print", "format", "list", "search", "static", "api"}
PLACES = [
    ("united states", "springfield", "40.000", "-80.000"),
    ("germany", "musterstadt", "50.000", "10.000"),
    ("(null)", "?", "0.000", "0.000"),
]
AGENTS = ["Mozilla/5.0 (X11; Linux x86_64) ExampleBrowser/1.0", "example-crawler/2.0", ""]

rng = random.Random(20261226)  # fixed seed: the output is reproducible


def fake_path(path: str) -> str:
    section = path.split("?")[0].strip("/").split("/")[0]
    out = "/" + (section if section in SECTIONS else "other")
    out += f"/{rng.randint(1000, 9912)}.{rng.randint(0, 99999):05d}"
    if "?" in path:
        out += "?query=example"
    return out + "x" * (len(path) - len(out) if len(path) > MAX_CHARS else 0)


def fake_backend(backend: str) -> str:
    if backend == "(null)":
        return backend
    if backend.startswith("fastlyshield--"):
        return "fastlyshield--shield_ssl_cache_tst_0000001_TST"
    return "EXAMPLESERVICEID--F_example_backend"


def synthesize(real: dict, n: int) -> dict:
    country, city, lat, long = rng.choice(PLACES)
    made_up = {
        "timestamp": f"2026-01-02T{n // 3600:02d}:{n // 60 % 60:02d}:{n % 60:02d}Z",
        "remote_addr": f"192.0.2.{rng.randint(1, 254)}",
        "geo_country": country,
        "geo_city": city,
        "geo_lat": lat,
        "geo_long": long,
        "host": real["host"] if real["host"] in HOSTS else "other.example.org",
        "path": fake_path(real["path"]),
        "referer": "https://example.com/page" if real["referer"] else "",
        "user_agent": rng.choice(AGENTS),
        "body_size": rng.randint(0, 5_000_000),
        "fastly_server": f"cache-tst-{rng.randint(1, 40):07d}-TST",
        "backend": fake_backend(real["backend"]),
    }
    # Fails with KeyError on a field that is in neither set, so a new one cannot leak through.
    return {key: value if key in COPIED else made_up[key] for key, value in real.items()}


def as_fastly(record: dict, real_text: str) -> bytes:
    """Format like Fastly does: "key":value, ", " between pairs, ttfb with 3 decimals."""
    text = ", ".join(f"{json.dumps(k)}:{json.dumps(v)}" for k, v in record.items())
    ttfb = re.search(r'"ttfb":([\d.]+)', real_text).group(1)
    return ("{" + re.sub(r'"ttfb":[^,}]+', f'"ttfb":{ttfb}', text) + "}\n").encode()


def handmade(base: dict) -> list[tuple[str, bytes]]:
    def made(**changes) -> bytes:
        return json.dumps({**base, **changes}).encode()

    def without(key: str) -> bytes:
        return json.dumps({k: v for k, v in base.items() if k != key}).encode()

    def raw(value: bytes) -> bytes:
        return made(user_agent="@@").replace(b"@@", value)

    cut = made(path="/search/?query=" + "a" * 9000)[:8400]
    return [
        # The one failure seen in production: a line cut off inside a string at about 8 KB.
        ("cut_off_in_string", cut),
        ("cut_off_after_comma", made()[:200].rsplit(b",", 1)[0] + b","),
        ("bad_escape", raw(rb"bad \x escape")),
        ("control_character", raw(b"tab\there")),
        ("empty", b""),
        ("not_an_object_list", b"[1, 2]"),
        ("not_an_object_string", b'"text"'),
        ("not_an_object_null", b"null"),
        ("trailing_data", made() + b" {}"),
        ("surrounding_whitespace", b"\n  " + made() + b" \n\n"),
        ("only_timestamp", b'{"timestamp": "2026-01-02T03:04:05Z"}'),
        ("duplicate_key", made()[:-1] + b', "state": "SECOND"}'),
        ("timestamp_missing", without("timestamp")),
        ("timestamp_garbage", made(timestamp="yesterday")),
        ("timestamp_null", made(timestamp=None)),
        ("timestamp_number", made(timestamp=1767323045)),
        ("timestamp_no_zone", made(timestamp="2026-01-02T03:04:05")),
        ("timestamp_offset", made(timestamp="2026-01-02T03:04:05+0530")),
        ("timestamp_offset_colon", made(timestamp="2026-01-02T03:04:05-05:00")),
        ("status_missing", without("status")),
        ("status_null", made(status=None)),
        ("status_zero", made(status=0)),
        ("status_text", made(status="200")),
        ("status_399", made(status=399)),
        ("status_400", made(status=400)),
        ("status_499", made(status=499)),
        ("status_500", made(status=500)),
        ("server_missing", without("fastly_server")),
        ("null_value", made(referer=None)),
        ("false_value", made(fastly_is_edge=False)),
        ("true_value", made(fastly_is_edge=True)),
        ("negative_number", made(body_size=-1)),
        ("large_integer", made(body_size=12345678901234567890)),
        ("unicode", made(user_agent="Zoë ∑ 😀")),
        ("unicode_unescaped", raw("Zoë ∑ 😀".encode())),
        ("invalid_utf8_byte", raw(b"a\xffb")),
        ("invalid_utf8_run", raw(b"a\xff\xfe\xfdb")),
        ("invalid_utf8_cut_sequence", raw(b"a\xe2\x82b")),
        ("invalid_utf8_surrogate", raw(b"a\xed\xa0\x80b")),
        ("at_limit", made(path="p" * MAX_CHARS)),
        ("over_limit", made(path="p" * (MAX_CHARS + 1))),
        ("multibyte_at_limit", made(path="é" * MAX_CHARS)),
        ("multibyte_over_limit", made(path="é∑😀" * MAX_CHARS)),
    ]


def main() -> None:
    chosen: dict[tuple, tuple[dict, str]] = {}
    for line in RAW.open():
        text = base64.b64decode(json.loads(line)["data_b64"]).decode()
        real = json.loads(text)
        key = (real["status"], real["state"], real["method"], real["host"] in HOSTS and real["host"],
               real["fastly_is_edge"], len(real["path"]) > MAX_CHARS)
        chosen.setdefault(key, (real, text))

    base = None
    with OUT.open("w") as out:
        def write(name: str, data: bytes) -> None:
            out.write(json.dumps({"name": name, "data_b64": base64.b64encode(data).decode()}) + "\n")

        for n, (real, text) in enumerate(chosen.values()):
            record = synthesize(real, n)
            base = base or record
            write(f"captured_{n:03d}", as_fastly(record, text))
        for name, data in handmade(base):
            write(name, data)
    print(f"{len(chosen)} from the capture, {len(handmade(base))} made by hand")


if __name__ == "__main__":
    main()
