-- +goose Up
-- The four definer functions (0023) work across tenants, so only the app's two groups may call
-- them (MAI-384). 0023 says so too, but only after it has handed them to mailrules_definer:
-- from then on their grants are that role's to give, and the owner is a member that may act as
-- it without having its rights (INHERIT FALSE, SET TRUE). Postgres answers such an owner with a
-- warning, not an error, and leaves the functions open to every login that can connect. So the
-- statements run as the role itself. Where the owner was a superuser, they change nothing.
SET ROLE mailrules_definer;
REVOKE ALL ON FUNCTION mailrules_tenants(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION mailrules_tenant_of(text, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION mailrules_email_in_use(text, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION mailrules_create_tenant(text, text, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION mailrules_tenants(text) TO mailrules_app, mailrules_worker;
GRANT EXECUTE ON FUNCTION mailrules_tenant_of(text, text, text) TO mailrules_app, mailrules_worker;
GRANT EXECUTE ON FUNCTION mailrules_email_in_use(text, bigint) TO mailrules_app, mailrules_worker;
GRANT EXECUTE ON FUNCTION mailrules_create_tenant(text, text, bigint) TO mailrules_app, mailrules_worker;
RESET ROLE;

-- A grant without effect is only a warning, which nobody reads: here it fails the migration.
-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
    'mailrules_tenants(text)', 'mailrules_tenant_of(text, text, text)',
    'mailrules_email_in_use(text, bigint)', 'mailrules_create_tenant(text, text, bigint)'
  ] LOOP
    IF has_function_privilege('public', f, 'EXECUTE')
      OR NOT has_function_privilege('mailrules_app', f, 'EXECUTE')
      OR NOT has_function_privilege('mailrules_worker', f, 'EXECUTE') THEN
      RAISE EXCEPTION '% is not closed to all but mailrules_app and mailrules_worker', f;
    END IF;
  END LOOP;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Nothing to undo: every earlier version calls the functions as the two groups only.
