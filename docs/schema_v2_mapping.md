# Quillon member API v2: field mapping (synthetic)

| v1 field | v2 field | Notes |
|---|---|---|
| member_id | memberId | same SYN-M-###### values |
| first_name | name.given | |
| last_name | name.family | |
| sex | sex | unchanged |
| birth_year | birthYear | integer |
| preferred_language | language | ISO 639-1 code (`en`, `es`) |
| phone | contact.phone | E.164 format |
| care_manager | assignedCareManager | |
| risk_level | riskTier | integer 1–4 |
| open_gaps | gaps[] | objects `{measure, status}`; status `open` or `closed` |
| last_contact_at | lastContact.at | ISO 8601, always UTC |
| last_contact_outcome | lastContact.outcome | |
| outreach_opt_out | consent.outreach | `granted` or `revoked` |
| enrollment_status | enrollment.status | |
| (none) | sourceUpdatedAt | ISO 8601 UTC, when Quillon last changed the record |

v1 endpoints are deprecated on 2026-12-23 at 06:00 ET. During the overlap, the same member may appear in both feeds.