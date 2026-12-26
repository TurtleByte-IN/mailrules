-- +goose Up
-- Plans to end (MAI-412), as sqlite/0042_plan_ends.sql describes them, kept to their tenant like
-- every table (0023). No foreign key: the row outlives the tenant.
CREATE TABLE plan_ends (
  tenant_id BIGINT PRIMARY KEY DEFAULT mailrules_tenant(),
  made      BIGINT NOT NULL,
  wish      TEXT NOT NULL,
  since     BIGINT NOT NULL,
  gone_at   BIGINT,
  came_back BOOLEAN NOT NULL DEFAULT FALSE,
  records   TEXT NOT NULL DEFAULT '[]',
  state     TEXT NOT NULL DEFAULT '',
  attempts  BIGINT NOT NULL DEFAULT 0,
  next_at   BIGINT,
  failing_since BIGINT,
  report_at BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX plan_ends_next ON plan_ends(next_at);

ALTER TABLE tenants ADD COLUMN checkout TEXT;

-- The owner sets FORCE aside for the rows, as in 0033.
ALTER TABLE tenants NO FORCE ROW LEVEL SECURITY;
ALTER TABLE users NO FORCE ROW LEVEL SECURITY;
ALTER TABLE forgotten NO FORCE ROW LEVEL SECURITY;
ALTER TABLE plans NO FORCE ROW LEVEL SECURITY;
UPDATE tenants SET checkout = '' WHERE id <> 1;
INSERT INTO plan_ends (tenant_id, made, wish, since, gone_at, records, next_at)
SELECT t.id, t.created_at, '', f.at * 1000 + 999, CASE WHEN t.external_id IS NULL THEN f.at * 1000 + 999 END,
  CASE WHEN p.record <> '' THEN json_build_array(p.record)::text ELSE '[]' END, CASE WHEN p.record <> '' THEN f.at END
FROM tenants t
JOIN (SELECT tenant_id, MAX(forgotten_at) AS at FROM forgotten GROUP BY tenant_id) f ON f.tenant_id = t.id
LEFT JOIN plans p ON p.tenant_id = t.id
WHERE t.id <> 1 AND NOT EXISTS (SELECT 1 FROM users u WHERE u.tenant_id = t.id AND u.id NOT IN (SELECT user_id FROM forgotten));
ALTER TABLE plans FORCE ROW LEVEL SECURITY;
ALTER TABLE forgotten FORCE ROW LEVEL SECURITY;
ALTER TABLE users FORCE ROW LEVEL SECURITY;
ALTER TABLE tenants FORCE ROW LEVEL SECURITY;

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
ALTER TABLE tenants DROP COLUMN checkout;
DROP TABLE plan_ends;
