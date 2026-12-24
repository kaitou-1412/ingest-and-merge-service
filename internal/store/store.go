// Package store persists source versions and golden records in Postgres.
package store

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/source"
)

//go:embed schema.sql
var schema string

// ErrNotFound is returned when an ID resolves to nobody in the tenant.
var ErrNotFound = errors.New("not found")

// ErrURL replaces the parse error, which could echo the password.
var ErrURL = errors.New("invalid DATABASE_URL")

// Store is safe for concurrent use.
type Store struct {
	pool  *pgxpool.Pool
	rules merge.Rules
}

// Member is a golden record with its opaque ID.
type Member struct {
	ID string
	merge.Golden
}

// Run summarises one ingest. It holds counts only.
type Run struct {
	ID            int64     `json:"id"`
	Kind          string    `json:"kind"`
	Status        string    `json:"status"`
	Received      int       `json:"received"`
	Inserted      int       `json:"inserted"`
	Duplicates    int       `json:"duplicates"`
	Rejected      int       `json:"rejected"`
	Flagged       int       `json:"flagged"`
	GoldenChanged int       `json:"golden_changed"`
	GoldenTotal   int       `json:"golden_total"`
	FinishedAt    time.Time `json:"finished_at"`
}

// Counts are tenant-wide totals.
type Counts struct {
	SourceIDs     int `json:"source_ids"`
	GoldenMembers int `json:"golden_members"`
	MergedPeople  int `json:"merged_people"`
	OptedOut      int `json:"opted_out"`
	GapsClosed    int `json:"gaps_closed_by_claims"`
	Claims        int `json:"claims"`
	Unassigned    int `json:"unassigned"` // on a worklist, but nobody's
	Stale         int `json:"stale"`      // not refreshed by v2 yet
	Reviews       int `json:"needs_review"`
	ReviewID      int `json:"review_identity_mismatch"`
	ReviewStatus  int `json:"review_enrollment_change"`
	DeadLetters   int `json:"dead_letters"`
}

// Flip is one change of the v2 feed switch.
type Flip struct {
	V2On bool      `json:"v2_on"`
	Role string    `json:"role"`
	At   time.Time `json:"at"`
}

// Status is what the status page shows. It holds no member data.
type Status struct {
	Counts Counts `json:"counts"`
	Runs   []Run  `json:"runs"`
	V2On   bool   `json:"v2_on"`
	Flips  []Flip `json:"v2_flips"`
}

// Unassigned is the care manager ID of members who have none.
const Unassigned = "unassigned"

// Open connects and applies the schema.
func Open(ctx context.Context, url string, rules merge.Rules) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, ErrURL
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{pool, rules}, nil
}

func (s *Store) Close()                         { s.pool.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// tenantTx is the only way this package reaches tenant data.
func (s *Store) tenantTx(ctx context.Context, tenant string, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Both settings are local to the transaction, so a pooled connection
		// never carries one tenant's identity into the next request.
		if _, err := tx.Exec(ctx, `SELECT set_config('role', 'ims_app', true), set_config('app.tenant_id', $1, true)`, tenant); err != nil {
			return err
		}
		return fn(tx)
	})
}

// IngestMembers stores one page and rebuilds the tenant's golden records.
func (s *Store) IngestMembers(ctx context.Context, tenant string, body []byte) (Run, error) {
	ms, bad, err := source.ParseMembers(body)
	if err != nil {
		return s.failed(ctx, tenant, "members", err)
	}
	run := Run{Kind: "members", Received: len(ms) + len(bad), Rejected: len(bad)}
	b := &pgx.Batch{}
	for _, m := range ms {
		if len(m.Issues) > 0 {
			run.Flagged++
		}
		b.Queue(`INSERT INTO member_versions (tenant_id, content_hash, member_id, record, issues)
			VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, tenant, m.Hash, m.MemberID, m.Record, nonNil(m.Issues)).Exec(run.countInsert)
	}
	return s.ingest(ctx, tenant, &run, b, bad)
}

// IngestClaims stores a claims feed and rebuilds the tenant's golden records.
func (s *Store) IngestClaims(ctx context.Context, tenant string, body []byte) (Run, error) {
	cs, bad, err := source.ParseClaims(body)
	if err != nil {
		return s.failed(ctx, tenant, "claims", err)
	}
	run := Run{Kind: "claims", Received: len(cs) + len(bad), Rejected: len(bad)}
	b := &pgx.Batch{}
	for _, c := range cs {
		b.Queue(`INSERT INTO claims (tenant_id, content_hash, record)
			VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, tenant, c.Hash, c.Claim).Exec(run.countInsert)
	}
	return s.ingest(ctx, tenant, &run, b, bad)
}

func (r *Run) countInsert(tag pgconn.CommandTag) error {
	r.Inserted += int(tag.RowsAffected())
	return nil
}

// failed records an unusable page and returns why it was unusable.
func (s *Store) failed(ctx context.Context, tenant, kind string, cause error) (Run, error) {
	run := Run{Kind: kind, Status: "failed"}
	if err := s.tenantTx(ctx, tenant, func(tx pgx.Tx) error { return insertRun(ctx, tx, tenant, &run) }); err != nil {
		return run, err
	}
	return run, cause
}

// ingest runs the inserts and the rebuild in one transaction: a page is applied
// completely or not at all.
func (s *Store) ingest(ctx context.Context, tenant string, run *Run, inserts *pgx.Batch, bad []source.Rejected) (Run, error) {
	run.Status = "succeeded"
	for _, r := range bad {
		inserts.Queue(`INSERT INTO dead_letters (tenant_id, content_hash, kind, reason, raw)
			VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, tenant, r.Hash, run.Kind, r.Reason, storable(string(r.Raw)))
	}
	err := s.writeTx(ctx, tenant, func(tx pgx.Tx) error {
		if err := tx.SendBatch(ctx, inserts).Close(); err != nil {
			return err
		}
		run.Duplicates = run.Received - run.Rejected - run.Inserted
		return s.rebuild(ctx, tx, tenant, run)
	})
	return *run, err
}

// writeTx allows one writer per tenant: concurrent replays queue here.
func (s *Store) writeTx(ctx context.Context, tenant string, fn func(pgx.Tx) error) error {
	return s.tenantTx(ctx, tenant, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenant); err != nil {
			return err
		}
		return fn(tx)
	})
}

// SetV2 turns the v2 feed on or off and rebuilds. v2 pages are still stored
// while it is off, so turning it back on loses nothing. Asking for the current
// state changes and logs nothing.
func (s *Store) SetV2(ctx context.Context, tenant string, on bool, role string) (changed bool, run Run, err error) {
	run = Run{Kind: "v2_off", Status: "succeeded"}
	if on {
		run.Kind = "v2_on"
	}
	err = s.writeTx(ctx, tenant, func(tx pgx.Tx) error {
		was, err := v2On(ctx, tx, tenant)
		if err != nil || was == on {
			return err
		}
		changed = true
		if _, err := tx.Exec(ctx, `INSERT INTO feed_flips (tenant_id, v2_on, role) VALUES ($1,$2,$3)`, tenant, on, role); err != nil {
			return err
		}
		return s.rebuild(ctx, tx, tenant, &run)
	})
	return changed, run, err
}

func v2On(ctx context.Context, tx pgx.Tx, tenant string) (on bool, err error) {
	err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT v2_on FROM feed_flips WHERE tenant_id=$1 ORDER BY id DESC LIMIT 1), true)`, tenant).Scan(&on)
	return on, err
}

// rebuild recomputes the tenant from stored versions and writes only what changed.
func (s *Store) rebuild(ctx context.Context, tx pgx.Tx, tenant string, run *Run) error {
	records, err := loadJSON[merge.Record](ctx, tx, `SELECT record FROM member_versions WHERE tenant_id=$1`, tenant)
	if err != nil {
		return err
	}
	claims, err := loadJSON[merge.Claim](ctx, tx, `SELECT record FROM claims WHERE tenant_id=$1`, tenant)
	if err != nil {
		return err
	}
	stored, err := loadJSON[merge.Golden](ctx, tx, `SELECT record FROM golden_members WHERE tenant_id=$1`, tenant)
	if err != nil {
		return err
	}
	on, err := v2On(ctx, tx, tenant)
	if err != nil {
		return err
	}
	res := merge.Build(records, claims, s.rules, on)
	changed, removed := diff(stored, res.Golden)
	run.GoldenTotal, run.GoldenChanged = len(res.Golden), len(changed)+len(removed)
	if err := insertRun(ctx, tx, tenant, run); err != nil {
		return err
	}
	b := &pgx.Batch{}
	for _, c := range changed {
		queueChange(b, tenant, run.ID, c)
	}
	for _, id := range removed {
		b.Queue(`DELETE FROM golden_members WHERE tenant_id=$1 AND primary_id=$2`, tenant, id)
	}
	b.Queue(`DELETE FROM merge_reviews WHERE tenant_id=$1`, tenant)
	for _, r := range res.Reviews {
		b.Queue(`INSERT INTO merge_reviews (tenant_id, source_ids, reason) VALUES ($1,$2,$3)`, tenant, r.SourceIDs, r.Reason)
	}
	return tx.SendBatch(ctx, b).Close()
}

// change is a golden record to write; action is set when its source IDs changed.
type change struct {
	merge.Golden
	action string
}

// diff compares by JSON, the form golden records are stored in. removed holds
// the primary IDs of people absorbed into someone else.
func diff(stored, built []merge.Golden) (changed []change, removed []string) {
	before := map[string]merge.Golden{}
	for _, g := range stored {
		before[g.PrimaryID] = g
	}
	for _, g := range built {
		prev := before[g.PrimaryID]
		delete(before, g.PrimaryID)
		if !sameJSON(prev, g) {
			changed = append(changed, change{g, auditAction(len(prev.SourceIDs), len(g.SourceIDs))})
		}
	}
	return changed, slices.Sorted(maps.Keys(before))
}

func auditAction(before, after int) string {
	switch {
	case after > max(before, 1):
		return "merged"
	case after < before:
		return "split"
	}
	return ""
}

func queueChange(b *pgx.Batch, tenant string, runID int64, c change) {
	g := c.Golden
	b.Queue(`INSERT INTO golden_members (tenant_id, primary_id, record, care_manager_id, language, open_gaps, opted_out)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (tenant_id, primary_id) DO UPDATE SET record=excluded.record,
		care_manager_id=excluded.care_manager_id, language=excluded.language, open_gaps=excluded.open_gaps, opted_out=excluded.opted_out`,
		tenant, g.PrimaryID, g, CareManagerID(g.CareManager), g.Language, nonNil(g.OpenGaps), g.OptOut)
	for _, id := range g.SourceIDs {
		b.Queue(`INSERT INTO member_refs (tenant_id, member_id, primary_id) VALUES ($1,$2,$3)
			ON CONFLICT (tenant_id, member_id) DO UPDATE SET primary_id=excluded.primary_id`, tenant, id, g.PrimaryID)
	}
	if c.action != "" {
		b.Queue(`INSERT INTO merge_audit (tenant_id, run_id, action, primary_id, source_ids, conflicts)
			VALUES ($1,$2,$3,$4,$5,$6)`, tenant, runID, c.action, g.PrimaryID, g.SourceIDs, nonNil(g.Conflicts))
	}
}

func insertRun(ctx context.Context, tx pgx.Tx, tenant string, r *Run) error {
	return tx.QueryRow(ctx, `INSERT INTO ingest_runs
		(tenant_id, kind, status, received, inserted, duplicates, rejected, flagged, golden_changed, golden_total)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id, finished_at`,
		tenant, r.Kind, r.Status, r.Received, r.Inserted, r.Duplicates, r.Rejected, r.Flagged, r.GoldenChanged, r.GoldenTotal).
		Scan(&r.ID, &r.FinishedAt)
}

const selectMember = `SELECT r.ref::text, g.record FROM golden_members g
	JOIN member_refs r ON r.tenant_id=g.tenant_id AND r.member_id=g.primary_id WHERE g.tenant_id=$1`

// Get resolves a golden ID, any merged record's former golden ID, or a source ID.
func (s *Store) Get(ctx context.Context, tenant, id string) (Member, error) {
	if storable(id) != id {
		return Member{}, ErrNotFound
	}
	ms, err := s.members(ctx, tenant, selectMember+` AND g.primary_id =
		(SELECT primary_id FROM member_refs WHERE tenant_id=$1 AND (member_id=$2 OR ref::text=$2) LIMIT 1)`, tenant, id)
	if err != nil {
		return Member{}, err
	}
	if len(ms) == 0 {
		return Member{}, ErrNotFound
	}
	return ms[0], nil
}

// Filter narrows a search; empty fields match everything.
type Filter struct {
	CareManager, Language, Gap string
	ContactableOnly            bool // drops opted-out, non-active and no-gap members
	Limit, Offset              int
}

// Search lists members in a stable order.
func (s *Store) Search(ctx context.Context, tenant string, f Filter) ([]Member, error) {
	return s.members(ctx, tenant, selectMember+` AND ($2='' OR g.care_manager_id=$2) AND ($3='' OR g.language=$3)
		AND ($4='' OR $4=ANY(g.open_gaps)) AND (NOT $5 OR (NOT g.opted_out AND g.record->>'Enrollment'='active' AND cardinality(g.open_gaps)>0))
		ORDER BY g.primary_id LIMIT NULLIF($6,0) OFFSET $7`,
		tenant, f.CareManager, f.Language, f.Gap, f.ContactableOnly, f.Limit, f.Offset)
}

func (s *Store) members(ctx context.Context, tenant, q string, args ...any) (out []Member, err error) {
	err = s.tenantTx(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (m Member, err error) {
			err = r.Scan(&m.ID, &m.Golden)
			return m, err
		})
		return err
	})
	return out, err
}

// Status returns totals, the most recent runs and the v2 switch history.
func (s *Store) Status(ctx context.Context, tenant string) (st Status, err error) {
	c := &st.Counts
	err = s.tenantTx(ctx, tenant, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM member_refs WHERE tenant_id=$1),
			(SELECT count(*) FROM claims WHERE tenant_id=$1),
			(SELECT count(*) FROM dead_letters WHERE tenant_id=$1),
			count(*), count(*) FILTER (WHERE jsonb_array_length(record->'SourceIDs')>1),
			count(*) FILTER (WHERE opted_out), count(*) FILTER (WHERE record->'Stale'='true'),
			count(*) FILTER (WHERE care_manager_id='`+Unassigned+`' AND NOT opted_out
				AND record->>'Enrollment'='active' AND cardinality(open_gaps)>0),
			COALESCE(sum(CASE jsonb_typeof(record->'ClosedGaps') WHEN 'array' THEN jsonb_array_length(record->'ClosedGaps') END), 0)
			FROM golden_members WHERE tenant_id=$1`, tenant).
			Scan(&c.SourceIDs, &c.Claims, &c.DeadLetters, &c.GoldenMembers, &c.MergedPeople, &c.OptedOut, &c.Stale, &c.Unassigned, &c.GapsClosed); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE reason=$2), count(*) FILTER (WHERE reason=$3)
			FROM merge_reviews WHERE tenant_id=$1`, tenant, merge.ReviewIdentityMismatch, merge.ReviewEnrollment).
			Scan(&c.Reviews, &c.ReviewID, &c.ReviewStatus); err != nil {
			return err
		}
		if st.V2On, err = v2On(ctx, tx, tenant); err != nil {
			return err
		}
		if st.Runs, err = collect[Run](ctx, tx, `SELECT id, kind, status, received, inserted, duplicates, rejected, flagged,
			golden_changed, golden_total, finished_at FROM ingest_runs WHERE tenant_id=$1 ORDER BY id DESC LIMIT 20`, tenant); err != nil {
			return err
		}
		st.Flips, err = collect[Flip](ctx, tx, `SELECT v2_on, role, at FROM feed_flips WHERE tenant_id=$1 ORDER BY id DESC LIMIT 20`, tenant)
		return err
	})
	return st, err
}

// Review is a case waiting for a person to decide. It holds IDs, not details.
type Review struct {
	Reason    string   `json:"reason"`
	SourceIDs []string `json:"source_ids"`
}

// Reviews lists every open case.
func (s *Store) Reviews(ctx context.Context, tenant string) (out []Review, err error) {
	err = s.tenantTx(ctx, tenant, func(tx pgx.Tx) error {
		out, err = collect[Review](ctx, tx, `SELECT reason, source_ids FROM merge_reviews WHERE tenant_id=$1 ORDER BY reason, source_ids`, tenant)
		return err
	})
	return out, err
}

func collect[T any](ctx context.Context, tx pgx.Tx, q, tenant string) ([]T, error) {
	rows, err := tx.Query(ctx, q, tenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

func loadJSON[T any](ctx context.Context, tx pgx.Tx, q, tenant string) ([]T, error) {
	rows, err := tx.Query(ctx, q, tenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[T])
}

func sameJSON(a, b merge.Golden) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// storable drops what Postgres text cannot hold: NUL and invalid UTF-8.
func storable(s string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slug turns a care manager's name into a URL-safe ID: "Farouk S." is farouk-s.
func Slug(s string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// CareManagerID gives members without a care manager a list of their own.
func CareManagerID(name string) string { return cmp.Or(Slug(name), Unassigned) }

// SafeError describes an error without values that could hold PHI: Postgres
// puts the offending row in its messages, so only the SQLSTATE is kept.
func SafeError(err error) string {
	var pg *pgconn.PgError
	var connect *pgconn.ConnectError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &pg):
		return "postgres " + pg.Code
	case errors.Is(err, ErrURL):
		return ErrURL.Error()
	case errors.As(err, &connect):
		return "cannot connect to the database"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return "internal error"
}
