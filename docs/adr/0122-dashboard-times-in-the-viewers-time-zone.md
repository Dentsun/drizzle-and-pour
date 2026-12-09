---
status: accepted
---

# Dashboard times are shown in the viewer's time zone

## Context

Decided by Claude on 2026-12-09 under Denton's standing grant for the sprint 7 click-through, and recorded here because the choice has more than one reasonable answer. Every customer page showed times in UTC and said so ("Times in UTC."), with the label `shortcut: UTC for everyone` in the code. A customer in Tokyo sees "Today, 01:49" for a payment made at 10:49 their time, and the day labels (Today, Yesterday) and the Account page's ranges follow the UTC day, not theirs. The server cannot know the viewer's zone from a normal request; the browser can.

## Considered Options

1. **A static script sets a `tz` cookie and the server formats in that zone (chosen).** `static/tz.js` reads `Intl.DateTimeFormat().resolvedOptions().timeZone`, writes it to a `tz` cookie and loads the page again once when the zone is new or has changed. The server reads the cookie on each request, loads the zone and formats every time, the Today and Yesterday labels and the ranges in it.
2. **A script that rewrites `<time>` elements after every htmx swap.** Rejected: the server still decides "Today" and "Yesterday", groups by day and starts the ranges in UTC, so the labels would be wrong around midnight, and every swap would flash UTC before the rewrite.
3. **Keep UTC.** Rejected: it is correct but reads wrongly to nearly every customer, and the page then has to explain itself.

## Decision

Option 1.

- The cookie is written by script (so not `HttpOnly`), `Path=/`, `SameSite=Lax`, `Secure` on https, one year. The script loads the page again only when the cookie it just wrote reads back, so a browser that blocks cookies does not loop, and it does so with `location.replace(location.href)`, a GET, so a page that answered a form post (a log-in error) never sends the form and its password again. It is a file under `static/`, loaded by the shared page skeleton, so the content security policy (`script-src 'self'`) and htmx need no change and no inline script or handler exists.
- The cookie is browser input. The server passes it to `time.LoadLocation` and uses UTC for a missing, empty, `Local` or unknown value; `LoadLocation` refuses names that are paths. The captions say "Times in <zone>." so a fallback says UTC.
- The binary imports `time/tzdata`, so a container with no zoneinfo still resolves zone names (about 450 KB).
- `when` formats in the zone of the `now` it is given; the customer's pages give it a `now` in the viewer's zone, the ops pages one in UTC. The ops view is an operator's view of business dates and stays UTC.
- The Account page's Today, 7 days and 30 days start at midnight in the viewer's zone. Postings are asked for by business date, so the page sends the UTC date of that instant (never a day too late), and then cuts the holds and the postings made before the instant itself, so a range holds nothing from before the viewer's midnight. A posting whose business date is the UTC day it was made on is never missed; a clearing posting carries the network's business date, which can be earlier than that day, so a range can lack it (as it could in UTC).

## Consequences

- The first page a browser loads is drawn twice (once in UTC, then in its zone). Later loads, and every htmx poll, use the cookie.
- A customer who travels sees the new zone after the next full page load, which loads again once.
- Times in the API clients list, the shelf's "Used ..." line and every activity row follow the cookie. Two people on the same account in different zones see different clock times for the same instant, by design.
- The dashboard now has one script of its own besides htmx. A script that clears the API-client secret on `pageshow` (ADR 0121) has a place to live, but is still not built.
- Without JavaScript the pages stay in UTC and say so.
