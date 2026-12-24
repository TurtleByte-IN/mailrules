-- +goose Up
-- Plans to end (MAI-412), as sqlite/0040_plan_ends.sql describes them, kept to their tenant like
-- every table (0023). No foreign key: the row outlives the tenant.
CREATE TABLE plan_ends (
  tenant_id     BIGINT PRIMARY KEY DEFAULT mailrules_tenant(),
  at_period_end BOOLEAN NOT NULL,
  since         BIGINT NOT NULL,
  records       TEXT NOT NULL DEFAULT '[]',
  state         TEXT NOT NULL DEFAULT '',
  version       BIGINT NOT NULL DEFAULT 0,
  attempts      BIGINT NOT NULL DEFAULT 0,
  next_at       BIGINT
);
CREATE INDEX plan_ends_next ON plan_ends(next_at);

ALTER TABLE plan_ends ENABLE ROW LEVEL SECURITY;
ALTER TABLE plan_ends FORCE ROW LEVEL SECURITY;
CREATE POLICY mailrules_tenant ON plan_ends USING (tenant_id = mailrules_tenant()) WITH CHECK (tenant_id = mailrules_tenant());
GRANT SELECT, INSERT, UPDATE, DELETE ON plan_ends TO mailrules_app, mailrules_worker;
-- The worker finds the tenants with a plan to end through mailrules_tenants('plan_ends').
CREATE POLICY mailrules_definer ON plan_ends FOR SELECT TO mailrules_definer USING (true);
GRANT SELECT ON plan_ends TO mailrules_definer;

-- mailrules_tenants learns the kind 'plan_ends', replaced as the definer (0030); its grants stay.
GRANT CREATE ON SCHEMA public TO mailrules_definer;
SET ROLE mailrules_definer;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION mailrules_tenants(kind text) RETURNS SETOF bigint
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
BEGIN
  CASE kind
    WHEN 'all' THEN RETURN QUERY SELECT id FROM tenants ORDER BY id;
    WHEN 'notices' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM notices WHERE handed_at IS NULL ORDER BY 1;
    WHEN 'moves' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM moves WHERE handed_at IS NULL ORDER BY 1;
    WHEN 'removed' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM removed_mailboxes ORDER BY 1;
    WHEN 'forgotten' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM forgotten ORDER BY 1;
    WHEN 'drafts' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM draft_jobs ORDER BY 1;
    WHEN 'seats' THEN RETURN QUERY SELECT tenant_id FROM seat_checks ORDER BY 1;
    WHEN 'plan_ends' THEN RETURN QUERY SELECT tenant_id FROM plan_ends WHERE next_at IS NOT NULL ORDER BY 1;
    ELSE RAISE EXCEPTION 'mailrules_tenants: unknown kind %', kind;
  END CASE;
END
$$;
-- +goose StatementEnd
RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM mailrules_definer;

-- +goose Down
GRANT CREATE ON SCHEMA public TO mailrules_definer;
SET ROLE mailrules_definer;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION mailrules_tenants(kind text) RETURNS SETOF bigint
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
BEGIN
  CASE kind
    WHEN 'all' THEN RETURN QUERY SELECT id FROM tenants ORDER BY id;
    WHEN 'notices' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM notices WHERE handed_at IS NULL ORDER BY 1;
    WHEN 'moves' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM moves WHERE handed_at IS NULL ORDER BY 1;
    WHEN 'removed' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM removed_mailboxes ORDER BY 1;
    WHEN 'forgotten' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM forgotten ORDER BY 1;
    WHEN 'drafts' THEN RETURN QUERY SELECT DISTINCT tenant_id FROM draft_jobs ORDER BY 1;
    WHEN 'seats' THEN RETURN QUERY SELECT tenant_id FROM seat_checks ORDER BY 1;
    ELSE RAISE EXCEPTION 'mailrules_tenants: unknown kind %', kind;
  END CASE;
END
$$;
-- +goose StatementEnd
RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM mailrules_definer;
DROP TABLE plan_ends;
