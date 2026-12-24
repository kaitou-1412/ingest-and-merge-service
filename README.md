# Ingest-and-merge service

Ingests member and claims exports, merges duplicates into one golden record per person, and serves
consent-aware records to care managers and outreach agents. All data is synthetic.

**Live:** https://ingest-and-merge-service.onrender.com (public page, counts only). It runs on free hosting that
sleeps when idle, so the first request can take about a minute.

## Try it

```sh
B=https://ingest-and-merge-service.onrender.com
session() { curl -s -X POST $B/v1/sessions -H "X-API-Key: $1" | sed 's/.*"token":"\([^"]*\)".*/\1/'; }

T=$(session demo-lakeshore-care-manager)
curl -s $B/v1/care-managers/farouk-s/worklist -H "Authorization: Bearer $T"
curl -s "$B/v1/members?care_manager=farouk-s&language=en&gap=BCS-E" -H "Authorization: Bearer $T"
curl -s $B/v1/members/SYN-M-847084 -H "Authorization: Bearer $T"      # merged from two source IDs

R=$(session demo-lakeshore-replay)                                    # re-ingest: golden_changed stays 0
curl -s -X POST $B/v1/ingest/replay -H "Authorization: Bearer $R"
```

| Demo key | Can do |
|---|---|
| `demo-lakeshore-care-manager` | Read full Lakeshore records |
| `demo-lakeshore-agent` | Read minimum fields, contactable members only |
| `demo-lakeshore-replay` | Re-ingest the bundled files and read counts |
| `demo-northfield-care-manager` | Read tenant two, which reuses some Lakeshore IDs |

These keys are public on purpose. The key that can post new data is not in this repo.

| Endpoint | Purpose |
|---|---|
| `POST /v1/sessions` | Exchange an API key for a 15-minute token |
| `GET /v1/members/{id}` | Look up by golden ID or any source ID |
| `GET /v1/members?care_manager=&language=&gap=&limit=&offset=` | Search |
| `GET /v1/care-managers/{id}/worklist` | Prioritised worklist, e.g. `farouk-s` |
| `GET /v1/care-managers/unassigned/worklist` | Members with an open gap but no care manager |
| `POST /v1/ingest/members`, `/v1/ingest/claims` | Ingest one page. Member pages may be v1 or v2 |
| `GET /v1/reviews` | Cases a person must decide: source IDs and reason |
| `PUT /v1/feeds/v2` | Rollback switch, `{"enabled": false}`. Needs the private ingest key |
| `POST /v1/ingest/replay` | Re-ingest the bundled files |
| `GET /v1/status`, `GET /` | Runs and counts (JSON for your tenant, public HTML for Lakeshore) |
| `GET /healthz`, `/readyz`, `/metrics` | Liveness, readiness, Prometheus metrics |

## Run it locally

Needs Docker and Go 1.27.

```sh
docker run -d --name ims-db -e POSTGRES_PASSWORD=local -p 127.0.0.1:5433:5432 postgres:17-alpine
export DATABASE_URL=postgres://postgres:local@localhost:5433/postgres
go run ./cmd/server          # http://localhost:8080, loads the sample files itself
```

Tests that need Postgres are skipped unless you name three throwaway databases, which they empty:

```sh
docker exec ims-db psql -U postgres -c 'CREATE DATABASE t1' -c 'CREATE DATABASE t2' -c 'CREATE DATABASE t3'
TEST_DATABASE_URL=postgres://postgres:local@localhost:5433/t1 \
TEST_API_DATABASE_URL=postgres://postgres:local@localhost:5433/t2 \
TEST_MAIN_DATABASE_URL=postgres://postgres:local@localhost:5433/t3 go test -race -coverpkg=./... ./...
```

With all three set, every file has at least 90% coverage. No function has a cognitive complexity above 15.

| Setting | Meaning |
|---|---|
| `DATABASE_URL` | Postgres 16 or later (required) |
| `TOKEN_SECRET` | Signs sessions; random at each start if unset |
| `LAKESHORE_INGEST_KEY` | Enables posting new Lakeshore data |
| `AGENT_PAUSE_DAYS` | Stop serving agents once data is this old; off by default |

## Choices

- **Go and Postgres.** One small binary, and transactions make each page all-or-nothing.
- **Merge is a pure function** of every stored record version, so order and repetition cannot matter. See `internal/merge`.
- **Auth:** API keys are exchanged for signed 15-minute tokens, because care managers share workstations.
- **Tenancy:** `tenant_id` leads every key, comes only from the token, and is enforced by row-level security under a restricted role.

## How records merge

- **Same person:** equal last name, birth year and phone, a matching or known-nickname first name, and no conflict on sex.
  Every pair in a group must match, so "Pat" cannot join a Patricia to a Patrick. Near misses go to `GET /v1/reviews`.
- **Conflicts:** v2 beats v1, then the newest `sourceUpdatedAt` wins. v1 has no update time, so v1 records are ordered by snapshot,
  then by last contact. Blanks never overwrite a value, whether from the same source ID or a duplicate.
- **Last contact:** an event, not a version, so the newest one wins from either feed.
- **Opt-out:** any opted-out version of any merged ID blocks outreach for good. Newer records do not clear it.
- **Gaps:** taken from the newest record that lists them (a missing list means unknown, not none), then closed by claims from that measure year under any of the person's IDs.
- **Worklist order:** risk, then number of open gaps, then longest since contact. Wrong numbers, then people reached in the
  last 7 days, go last. Excluded members are counted by reason.

## Source API v2

Both feeds go to the same endpoint and are told apart by `apiVersion`; an unknown version is refused. v2 becomes the same internal
record as v1 (`internal/source/v2.go`), and the two-feed rules live in `internal/merge/feeds.go`.

- **Nothing blocked becomes contactable.** An opt-out or deceased status from either feed is final, and `granted` clears nothing. If v1
  says `pending` and v2 says `active`, the member stays blocked and is flagged. A missing or unclear consent field blocks outreach.
- **Same ID, different person.** All 4 IDs in both sample feeds have a different name, birth year and phone in v2. If first name, birth
  year or sex conflicts, v1 keeps the ID, the v2 details are held for review, and v2's blocks still apply, also to
  the same person under another ID.
- **People merged in v1 stay merged** when v2 changes a phone or last name. Only a conflicting first name, birth year or sex splits them.
- **Call order does not move.** Members known from v1 keep their v1 risk level.
- **Nobody is dropped.** Members not in v2 yet stay on their list, marked `stale`. The status page counts stale, unassigned and review cases.
- **Rollback switch.** Turning v2 off returns worklists to v1 details at once, while v2's blocks stay. Every flip is logged and shown on
  the status page. v2 pages are still stored while it is off.

Loading the v2 sample gives 113 people (one new), 17 opted out, 91 on care managers' lists (one opted out, one deceased) and 1 unassigned.

## Data issues found

| Issue | Handling |
|---|---|
| v2 reuses 4 v1 IDs for people with different details | Held for review; see above |
| 3 people appear under two IDs (Guadalupe/Lupe, Jon/Jonathan, Pat/Patricia) | Merged: 115 rows become 112 people |
| 26 phone numbers are shared by different people | Phone alone never merges |
| Pat and Patricia have the same contact instant in two offsets, but different care managers | Fixed tie-break; conflict recorded |
| Opt-out is coded `Y`, `yes`, `TRUE`, `1`, `N`, `no`, `0` and blank | Normalised: 17 rows, 16 people. Unknown values block outreach |
| Mixed `Z`, `-05:00` and `-06:00` offsets | Converted to UTC |
| 13 rows have no last contact; 20 say `wrong_number` | Never contacted ranks first within its group; wrong numbers rank low |
| Some contacts are dated after the 2026-12-16 snapshot | Kept; event time still decides |
| Claims carry no payment status or blood-pressure reading | See assumptions |
| 4 of 8 claims are informational | Stored, close nothing |

## Assumptions to confirm

- **Quality team:** a claim closes a gap when its note is `closes_gap`. We wanted paid claims only, plus a controlled reading
  for CBP, but the feed has neither. Rules are set per measure in `DefaultRules`. The measure year is assumed to end 2026-12-31.
- **Aisha (compliance):** agents see first name, phone, language and open gaps, and only for members with a gap to
  call about. For blocked members they learn only that.
  How a member opts back in is undecided.
- **Rachel:** `pending` and `deceased` members are not called.
- **Quillon:** `riskTier` 4 is the highest (one table in `v2.go`), and the mismatched v2 IDs are not the v1 members.
- **Staleness:** `stale` means not refreshed by v2 yet. Our kickoff note paused agents after 7 days, but the sample snapshot is
  already older than that, so the pause ships as a setting that is off.
- A contact time without an offset is flagged and never wins on recency.

## Cut

- **Live source client and queue:** the API is fictional; the note below covers both.
- **Review screen and opt-out reversal:** cases are recorded and counted, but resolved by hand. Only compliance may clear an opt-out.
- **SSO, per-user audit of reads, key rotation, login rate limits:** needed before real PHI.
- **Partial rebuilds:** each page rebuilds its tenant, which is simple and fine at this size only.

## Architecture note: 5M records per tenant

<!-- note:start -->
**The source is the bottleneck.** 5M records at 50 per page is 100,000 pages. At 5 requests a second, a full pull takes at least 5.6 hours. We would ask for an `updated_since` filter or larger pages before tuning anything else.

**Queue.** A scheduler enqueues one job per tenant and page. Fetchers save each raw page to object storage and enqueue a merge job. Merge jobs are partitioned by a hash of tenant, last name, birth year and phone, so possible duplicates always reach the same worker in order.

**Backpressure.** Queues are bounded. When merge lag passes a limit, fetchers stop taking jobs, so work waits in the source, not in memory. Per-tenant concurrency caps stop one plan starving another.

**Idempotency keys.** Pages use tenant, snapshot and page number. Records use tenant and content hash, as today. Delivery can then be at-least-once, because repeats insert nothing.

**Retry and backoff.** One token bucket per source is shared by all fetchers. On 429 we honour `Retry-After`; on 5xx or timeouts we back off exponentially with jitter, up to a cap. After several failures a job moves to a dead-letter queue and raises an alert. The run is marked incomplete, never successful.

**What must change here.** Today each page rebuilds the whole tenant. At 5M we would rebuild only the match groups a page touches, load in bulk with `COPY`, and partition tables by tenant.

**What Postgres gives up.** One primary caps write throughput, and tenants share its resources. Search beyond simple filters would need another index. Keeping every version costs storage and needs a retention policy. In return we get transactions, row-level security and one system to run, which matters more while wrong merges are the main risk.
<!-- note:end -->
