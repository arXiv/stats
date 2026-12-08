from collections.abc import Callable
from datetime import UTC, date, datetime, time, timedelta

from flask import Response, request

from stats_api.utils import get_arxiv_current_time, url_param_to_date

HOUR = 3600
DAY = 86400
YEAR = 31557600

# a date's hourly data is complete once its last hour is aggregated
DATE_COMPLETE_AFTER = timedelta(hours=3)

# the monthly_submissions function runs daily at 05:00 arXiv local time
# (terraform/monthly_submissions/main.tf). cached submissions data expires a few
# minutes later, so the new counts are served as soon as they are written.
SUBMISSIONS_REFRESH_TIME = time(5, 10)


def seconds_until(refresh: time, now: datetime) -> int:
    """Seconds from now (timezone aware) until the next refresh time in now's zone."""
    refresh_at = datetime.combine(now.date(), refresh, tzinfo=now.tzinfo)
    if refresh_at <= now:
        refresh_at = datetime.combine(
            now.date() + timedelta(days=1), refresh, tzinfo=now.tzinfo
        )

    # subtract in UTC: same-zone subtraction ignores a DST change in between
    return int((refresh_at.astimezone(UTC) - now.astimezone(UTC)).total_seconds())


def _max_age_for_monthly_submissions() -> int:
    return seconds_until(SUBMISSIONS_REFRESH_TIME, get_arxiv_current_time())


def max_age_for_date(requested: date | None, now: datetime) -> int:
    complete_before = (now - DATE_COMPLETE_AFTER).date()

    if requested is not None and requested < complete_before:
        return YEAR
    return HOUR


def _max_age_for_requested_date() -> int:
    requested = request.args.get("date", type=url_param_to_date)

    return max_age_for_date(requested, get_arxiv_current_time())


def _max_age_for_monthly_downloads() -> int:
    # if the request provides latest_hour, cache for a year. if not, cache it for an
    # hour, as a new hour of data is added every hour, which changes the answer.
    return YEAR if "latest_hour" in request.args else HOUR


# endpoint -> (surrogate keys, max age in seconds or a function returning it)
CACHE_POLICY: dict[str, tuple[list[str], int | Callable[[], int]]] = {
    "stats_ui.main": (["stats", "main"], YEAR),
    "stats_ui.today": (["stats", "today"], _max_age_for_requested_date),
    "stats_ui.monthly_submissions": (
        ["stats", "submissions", "monthly"],
        _max_age_for_monthly_submissions,
    ),
    "stats_ui.monthly_downloads": (["stats", "downloads", "monthly"], HOUR),
    "stats_api.get_hourly_requests": (
        ["stats", "requests", "hourly"],
        _max_age_for_requested_date,
    ),
    # get_hourly was browse's name for get_hourly_requests. it redirects there so old
    # links and scripts keep working. the same request always redirects to the same
    # place, so the redirect can be cached for a day.
    "stats_api.get_hourly": (["stats", "requests", "hourly"], DAY),
    "stats_api.get_monthly_submissions": (
        ["stats", "submissions", "monthly"],
        _max_age_for_monthly_submissions,
    ),
    "stats_api.get_monthly_downloads": (
        ["stats", "downloads", "monthly"],
        _max_age_for_monthly_downloads,
    ),
    "static": (["stats", "static"], DAY),
}


def set_fastly_headers(response: Response) -> Response:
    policy = CACHE_POLICY.get(request.endpoint or "")
    if policy is None or response.status_code >= 400:
        return response

    keys, max_age = policy
    age = max_age if isinstance(max_age, int) else max_age()

    response.headers["Surrogate-Control"] = (
        f"max-age={age}, stale-while-revalidate=60, stale-if-error={DAY}"
    )
    response.headers["Surrogate-Key"] = " ".join(keys)

    return response
