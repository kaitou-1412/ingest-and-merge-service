// Package store persists source versions and golden records in Postgres.
package store

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	Reviews       int `json:"merges_needing_review"`
	DeadLetters   int `json:"dead_letters"`
}

// Open connects and applies the schema.
func Open(ctx context.Context, url string, rules merge.Rules) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, errors.New("invalid DATABASE_URL") // the cause could echo the password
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
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE ims_app`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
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
	return s.ingest(ctx, tenant, run, bad, func(b *pgx.Batch) {
		for _, m := range ms {
			issues := m.Issues
			if issues == nil {
				issues = []string{}
			}
			b.Queue(`INSERT INTO member_versions (tenant_id, content_hash, member_id, record, issues)
				VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, tenant, m.Hash, m.MemberID, m.Record, issues)
		}
	}, countIssues(ms))
}

// IngestClaims stores a claims feed and rebuilds the tenant's golden records.
func (s *Store) IngestClaims(ctx context.Context, tenant string, body []byte) (Run, error) {
	cs, bad, err := source.ParseClaims(body)
	if err != nil {
		return s.failed(ctx, tenant, "claims", err)
	}
	run := Run{Kind: "claims", Received: len(cs) + len(bad), Rejected: len(bad)}
	return s.ingest(ctx, tenant, run, bad, func(b *pgx.Batch) {
		for _, c := range cs {
			b.Queue(`INSERT INTO claims (tenant_id, content_hash, record)
				VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, tenant, c.Hash, c.Claim)
		}
	}, 0)
}

func countIssues(ms []source.Member) (n int) {
	for _, m := range ms {
		if len(m.Issues) > 0 {
			n++
		}
	}
	return n
}

func (s *Store) failed(ctx context.Context, tenant, kind string, cause error) (Run, error) {
	run := Run{Kind: kind, Status: "failed"}
	if err := s.tenantTx(ctx, tenant, func(tx pgx.Tx) error { return insertRun(ctx, tx, tenant, &run) }); err != nil {
		return run, err
	}
	return run, cause
}

func (s *Store) ingest(ctx context.Context, tenant string, run Run, bad []source.Rejected, queue func(*pgx.Batch), flagged int) (Run, error) {
	run.Status, run.Flagged = "succeeded", flagged
	err := s.tenantTx(ctx, tenant, func(tx pgx.Tx) error {
		// One writer per tenant: concurrent replays queue here.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenant); err != nil {
			return err
		}
		b := &pgx.Batch{}
		queue(b)
		res := tx.SendBatch(ctx, b)
		for range b.Len() {
			tag, err := res.Exec()
			if err != nil {
				_ = res.Close()
				return err
			}
			run.Inserted += int(tag.RowsAffected())
		}
		if err := res.Close(); err != nil {
			return err
		}
		run.Duplicates = run.Received - run.Rejected - run.Inserted
		for _, r := range bad {
			if _, err := tx.Exec(ctx, `INSERT INTO dead_letters (tenant_id, content_hash, kind, reason, raw)
				VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, tenant, r.Hash, run.Kind, r.Reason, string(r.Raw)); err != nil {
				return err
			}
		}
		return s.rebuild(ctx, tx, tenant, &run)
	})
	return run, err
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
	res := merge.Build(records, claims, s.rules)

	type old struct {
		fingerprint string
		sources     []string
	}
	before := map[string]old{}
	rows, err := tx.Query(ctx, `SELECT primary_id, fingerprint, record FROM golden_members WHERE tenant_id=$1`, tenant)
	if err != nil {
		return err
	}
	var id, fp string
	var g merge.Golden
	if _, err := pgx.ForEachRow(rows, []any{&id, &fp, &g}, func() error {
		before[id] = old{fp, g.SourceIDs}
		g = merge.Golden{}
		return nil
	}); err != nil {
		return err
	}

	type event struct {
		action string
		g      merge.Golden
	}
	var events []event
	b := &pgx.Batch{}
	for _, g := range res.Golden {
		fp := fingerprint(g)
		prev, existed := before[g.PrimaryID]
		delete(before, g.PrimaryID)
		if prev.fingerprint == fp {
			continue
		}
		run.GoldenChanged++
		b.Queue(`INSERT INTO golden_members (tenant_id, primary_id, fingerprint, record, care_manager_id, language, open_gaps, opted_out)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, primary_id) DO UPDATE SET fingerprint=excluded.fingerprint, record=excluded.record,
			care_manager_id=excluded.care_manager_id, language=excluded.language, open_gaps=excluded.open_gaps, opted_out=excluded.opted_out`,
			tenant, g.PrimaryID, fp, g, Slug(g.CareManager), g.Language, nonNil(g.OpenGaps), g.OptOut)
		for _, sid := range g.SourceIDs {
			b.Queue(`INSERT INTO member_refs (tenant_id, member_id, primary_id) VALUES ($1,$2,$3)
				ON CONFLICT (tenant_id, member_id) DO UPDATE SET primary_id=excluded.primary_id`, tenant, sid, g.PrimaryID)
		}
		if (existed || len(g.SourceIDs) > 1) && !slices.Equal(prev.sources, g.SourceIDs) {
			events = append(events, event{"merged", g})
			if len(g.SourceIDs) < len(prev.sources) {
				events[len(events)-1].action = "split"
			}
		}
	}
	for id := range before { // absorbed into another person
		run.GoldenChanged++
		b.Queue(`DELETE FROM golden_members WHERE tenant_id=$1 AND primary_id=$2`, tenant, id)
	}
	b.Queue(`DELETE FROM merge_reviews WHERE tenant_id=$1`, tenant)
	for _, r := range res.Reviews {
		b.Queue(`INSERT INTO merge_reviews (tenant_id, source_ids, reason) VALUES ($1,$2,$3)`, tenant, r.SourceIDs, r.Reason)
	}
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return err
	}
	run.GoldenTotal = len(res.Golden)
	if err := insertRun(ctx, tx, tenant, run); err != nil {
		return err
	}
	for _, e := range events {
		if _, err := tx.Exec(ctx, `INSERT INTO merge_audit (tenant_id, run_id, action, primary_id, source_ids, conflicts)
			VALUES ($1,$2,$3,$4,$5,$6)`, tenant, run.ID, e.action, e.g.PrimaryID, e.g.SourceIDs, nonNil(e.g.Conflicts)); err != nil {
			return err
		}
	}
	return nil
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
	ContactableOnly            bool // drops opted-out and non-active members
	Limit, Offset              int
}

// Search lists members in a stable order.
func (s *Store) Search(ctx context.Context, tenant string, f Filter) ([]Member, error) {
	return s.members(ctx, tenant, selectMember+` AND ($2='' OR g.care_manager_id=$2) AND ($3='' OR g.language=$3)
		AND ($4='' OR $4=ANY(g.open_gaps)) AND (NOT $5 OR (NOT g.opted_out AND g.record->>'Enrollment'='active'))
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

// Status returns totals and the most recent runs.
func (s *Store) Status(ctx context.Context, tenant string) (c Counts, runs []Run, err error) {
	err = s.tenantTx(ctx, tenant, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM member_refs WHERE tenant_id=$1),
			(SELECT count(*) FROM golden_members WHERE tenant_id=$1),
			(SELECT count(*) FROM golden_members WHERE tenant_id=$1 AND jsonb_array_length(record->'SourceIDs')>1),
			(SELECT count(*) FROM golden_members WHERE tenant_id=$1 AND opted_out),
			(SELECT count(*) FROM golden_members, jsonb_array_elements(CASE jsonb_typeof(record->'ClosedGaps')
				WHEN 'array' THEN record->'ClosedGaps' ELSE '[]' END) WHERE tenant_id=$1),
			(SELECT count(*) FROM claims WHERE tenant_id=$1),
			(SELECT count(*) FROM merge_reviews WHERE tenant_id=$1),
			(SELECT count(*) FROM dead_letters WHERE tenant_id=$1)`, tenant).
			Scan(&c.SourceIDs, &c.GoldenMembers, &c.MergedPeople, &c.OptedOut, &c.GapsClosed, &c.Claims, &c.Reviews, &c.DeadLetters); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, kind, status, received, inserted, duplicates, rejected, flagged,
			golden_changed, golden_total, finished_at FROM ingest_runs WHERE tenant_id=$1 ORDER BY id DESC LIMIT 20`, tenant)
		if err != nil {
			return err
		}
		runs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Run])
		return err
	})
	return c, runs, err
}

func loadJSON[T any](ctx context.Context, tx pgx.Tx, q, tenant string) ([]T, error) {
	rows, err := tx.Query(ctx, q, tenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[T])
}

func fingerprint(g merge.Golden) string {
	b, _ := json.Marshal(g)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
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

// SafeError describes an error without values that could hold PHI: Postgres
// puts the offending row in its messages, so only the SQLSTATE is kept.
func SafeError(err error) string {
	var pg *pgconn.PgError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &pg):
		return "postgres " + pg.Code
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return "internal error"
}
