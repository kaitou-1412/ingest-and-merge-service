-- Every tenant table leads its primary key with tenant_id and is guarded by
-- row-level security. Requests run as ims_app, which cannot bypass it.
DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'ims_app') THEN
    CREATE ROLE ims_app NOLOGIN NOBYPASSRLS;
  END IF;
END $$;
GRANT ims_app TO CURRENT_USER WITH SET TRUE;

-- Append-only: each distinct record version is stored once, keyed by content.
CREATE TABLE IF NOT EXISTS member_versions (
  tenant_id text NOT NULL, content_hash text NOT NULL, member_id text NOT NULL,
  record jsonb NOT NULL, issues text[] NOT NULL DEFAULT '{}',
  received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, content_hash));
CREATE TABLE IF NOT EXISTS claims (
  tenant_id text NOT NULL, content_hash text NOT NULL, record jsonb NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, content_hash));
-- One permanent opaque ID per source ID; a person uses their primary's.
CREATE TABLE IF NOT EXISTS member_refs (
  tenant_id text NOT NULL, member_id text NOT NULL,
  ref uuid NOT NULL DEFAULT gen_random_uuid(), primary_id text NOT NULL,
  PRIMARY KEY (tenant_id, member_id), UNIQUE (tenant_id, ref));
CREATE TABLE IF NOT EXISTS golden_members (
  tenant_id text NOT NULL, primary_id text NOT NULL,
  record jsonb NOT NULL, care_manager_id text NOT NULL, language text NOT NULL,
  open_gaps text[] NOT NULL, opted_out boolean NOT NULL,
  PRIMARY KEY (tenant_id, primary_id));
ALTER TABLE golden_members DROP COLUMN IF EXISTS fingerprint; -- used by the first release
CREATE INDEX IF NOT EXISTS golden_by_manager ON golden_members (tenant_id, care_manager_id);
CREATE TABLE IF NOT EXISTS merge_reviews (
  tenant_id text NOT NULL, source_ids text[] NOT NULL, reason text NOT NULL,
  PRIMARY KEY (tenant_id, source_ids, reason));
CREATE TABLE IF NOT EXISTS ingest_runs (
  tenant_id text NOT NULL, id bigint GENERATED ALWAYS AS IDENTITY, kind text NOT NULL,
  status text NOT NULL, received int NOT NULL DEFAULT 0, inserted int NOT NULL DEFAULT 0,
  duplicates int NOT NULL DEFAULT 0, rejected int NOT NULL DEFAULT 0, flagged int NOT NULL DEFAULT 0,
  golden_changed int NOT NULL DEFAULT 0, golden_total int NOT NULL DEFAULT 0,
  finished_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, id));
CREATE TABLE IF NOT EXISTS dead_letters (
  tenant_id text NOT NULL, content_hash text NOT NULL, kind text NOT NULL,
  reason text NOT NULL, raw text NOT NULL, received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, kind, content_hash));
CREATE TABLE IF NOT EXISTS merge_audit (
  tenant_id text NOT NULL, id bigint GENERATED ALWAYS AS IDENTITY, run_id bigint NOT NULL,
  action text NOT NULL, primary_id text NOT NULL, source_ids text[] NOT NULL,
  conflicts text[] NOT NULL, at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, id));

-- Every flip of the v2 feed. The latest row is the current state; none means on.
CREATE TABLE IF NOT EXISTS feed_flips (
  tenant_id text NOT NULL, id bigint GENERATED ALWAYS AS IDENTITY, v2_on boolean NOT NULL,
  role text NOT NULL, at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, id));

DO $$ DECLARE t text; BEGIN
  FOREACH t IN ARRAY ARRAY['member_versions','claims','member_refs','golden_members',
                           'merge_reviews','ingest_runs','dead_letters','merge_audit','feed_flips'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
    EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
    EXECUTE format('CREATE POLICY tenant_isolation ON %I USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO ims_app', t);
  END LOOP;
END $$;
