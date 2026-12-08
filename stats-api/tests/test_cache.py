from datetime import date, datetime, time
from zoneinfo import ZoneInfo

import pytest
from flask import Response

from stats_api.cache import (
    CACHE_POLICY,
    HOUR,
    SUBMISSIONS_REFRESH_TIME,
    YEAR,
    max_age_for_date,
    seconds_until,
    set_fastly_headers,
)

NY = ZoneInfo("America/New_York")


@pytest.mark.parametrize(
    ("requested", "now", "expected"),
    [
        # yesterday is complete once its last hour has been aggregated
        (date(2025, 11, 10), datetime(2025, 11, 11, 4, tzinfo=NY), YEAR),
        (date(2025, 11, 10), datetime(2025, 11, 11, 1, tzinfo=NY), HOUR),
        (date(2025, 11, 11), datetime(2025, 11, 11, 12, tzinfo=NY), HOUR),
        (date(2025, 11, 12), datetime(2025, 11, 11, 12, tzinfo=NY), HOUR),
        (None, datetime(2025, 11, 11, 12, tzinfo=NY), HOUR),
    ],
)
def test_max_age_for_date(requested, now, expected):
    assert max_age_for_date(requested, now) == expected


@pytest.mark.parametrize(
    ("now", "expected"),
    [
        # before the refresh time: expires at today's refresh
        (datetime(2026, 12, 8, 0, 0, tzinfo=NY), 5 * HOUR + 10 * 60),
        (datetime(2026, 12, 8, 5, 9, 59, tzinfo=NY), 1),
        # at or after it: expires at tomorrow's refresh
        (datetime(2026, 12, 8, 5, 10, tzinfo=NY), 24 * HOUR),
        (datetime(2026, 12, 8, 23, 10, tzinfo=NY), 6 * HOUR),
        # DST starts 2026-03-08 at 2am (23 hour day), ends 2026-11-01 (25 hours)
        (datetime(2026, 3, 7, 5, 10, tzinfo=NY), 23 * HOUR),
        (datetime(2026, 10, 31, 5, 10, tzinfo=NY), 25 * HOUR),
    ],
)
def test_seconds_until(now, expected):
    assert seconds_until(time(5, 10), now) == expected


def test_submissions_refresh_follows_the_function_run():
    # monthly_submissions runs at 05:00 arXiv local time
    assert SUBMISSIONS_REFRESH_TIME > time(5, 0)


def test_every_route_has_a_cache_policy(app):
    endpoints = {rule.endpoint for rule in app.url_map.iter_rules()}

    assert endpoints == set(CACHE_POLICY)


@pytest.mark.parametrize(
    ("path", "status", "expected"),
    [
        ("/stats/monthly_downloads", 200, ("max-age=3600,", "stats downloads monthly")),
        (
            "/stats/get_monthly_downloads?latest_hour=2025110100",
            200,
            ("max-age=31557600,", "stats downloads monthly"),
        ),
        (
            "/stats/get_monthly_downloads",
            200,
            ("max-age=3600,", "stats downloads monthly"),
        ),
        ("/stats/get_hourly", 301, ("max-age=86400,", "stats requests hourly")),
        ("/stats/monthly_downloads", 500, None),
        ("/stats/not-a-route", 200, None),
    ],
)
def test_set_fastly_headers(app, path, status, expected):
    with app.test_request_context(path):
        response = set_fastly_headers(Response(status=status))

    if expected is None:
        assert "Surrogate-Control" not in response.headers
    else:
        control, keys = expected
        assert response.headers["Surrogate-Control"] == (
            f"{control} stale-while-revalidate=60, stale-if-error=86400"
        )
        assert response.headers["Surrogate-Key"] == keys


@pytest.mark.parametrize(
    "path", ["/stats/monthly_submissions", "/stats/get_monthly_submissions"]
)
def test_submissions_cached_until_after_the_daily_count(app, monkeypatch, path):
    # 23:10 ET: the next count is at 05:00, cached data expires at 05:10
    monkeypatch.setattr(
        "stats_api.cache.get_arxiv_current_time",
        lambda: datetime(2026, 12, 8, 23, 10, tzinfo=NY),
    )

    with app.test_request_context(path):
        response = set_fastly_headers(Response(status=200))

    assert response.headers["Surrogate-Control"].startswith("max-age=21600,")
    assert response.headers["Surrogate-Key"] == "stats submissions monthly"
