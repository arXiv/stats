# fastly-log-ingest

Copies Fastly request logs from a Pub/Sub subscription to Cloud Logging. Fastly cannot send logs
to Cloud Logging itself.

This replaces the Python service in
[arxiv-base](https://github.com/arXiv/arxiv-base/tree/develop/arxiv/ops/fastly_log_ingest). It is
not deployed yet.

Each message becomes one log entry. Entries are written in batches, and a message is acked only
after its entry is written. A message can be written twice, but is not lost:

- Cloud Logging is down, or refuses the service's credentials: the batch is retried for
  `WRITE_RETRY_LIMIT`, then given back to Pub/Sub.
- Cloud Logging rejects one entry as invalid: that entry is logged, counted and dropped.
- A message is not valid JSON or has no usable `timestamp`: it is logged, counted and dropped.
- SIGTERM or SIGINT: the messages in hand are finished first, for at most `SHUTDOWN_TIMEOUT`.

## Settings

Environment variables. The first three have no default, so that a copy started by hand cannot take
messages from production by accident. Durations are written like `30s` or `10m`.

| Name | Default | |
|---|---|---|
| `PROJECT_ID` | required | |
| `SUBSCRIPTION_ID` | required | |
| `LOGGER_NAME` | required | log to write to, without the project |
| `BATCH_MAX_ENTRIES` | 1000 | a batch is written when it reaches this, |
| `BATCH_MAX_BYTES` | 5000000 | or this (the API takes at most 10 MB), |
| `BATCH_MAX_DELAY` | 1s | or this |
| `WRITERS` | 8 | batches written at the same time |
| `WRITE_TIMEOUT` | 30s | for one write call |
| `WRITE_RETRY_LIMIT` | 10m | |
| `MAX_OUTSTANDING_MESSAGES` | 20000 | received and not yet acked; bounds memory use |
| `MAX_OUTSTANDING_BYTES` | 64000000 | the same, in bytes |
| `MAX_VALUE_CHARS` | 2048 | longer values are cut and end in `-TRUNCATED` |
| `DROP_SHIELD` | false | drop lines logged by Fastly shield nodes |
| `SHUTDOWN_TIMEOUT` | 8s | |
| `REPORT_PERIOD` | 1m | how often to log the counts |

## Development

```sh
go test -race ./...
LIVE_LOGGING_PROJECT=arxiv-development go test -run LiveDryRun -v ./internal/ingest  # real API, stores nothing
./loadtest.sh                                       # throughput on half a CPU; needs Docker
docker build -t fastly-log-ingest .
```

Go 1.21 or later is enough to start with: it downloads the version named in `go.mod`.

Merging to `main` pushes an image tagged with the commit SHA. There is no `latest` tag, and a push
deploys nothing.

`testdata/golden.jsonl` is what the Python service makes of `testdata/fixtures.jsonl`. This
repository is public, so the fixtures are synthetic: `make_fixtures.py` builds them from a raw
capture that is not committed, and `make_golden.py` runs the Python on them. The one difference
allowed is in the text of `ttfb`, where `0.120` stays `0.120` and the Python writes `0.12`.
