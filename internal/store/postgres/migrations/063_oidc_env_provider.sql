-- 063: the sign-in provider configured from the environment (OIDC_*).
-- env_managed marks the one row per tenant that startup writes from the
-- environment; only that row creates users on first login. jit_role is the
-- role name given to a subject seen for the first time ('' refuses it) and
-- admin_subjects (a JSON array of subjects) names the workspace admins.
-- Rows written any other way keep the explicit link step.

ALTER TABLE oidc_providers
    ADD COLUMN env_managed    BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN jit_role       TEXT NOT NULL DEFAULT '',
    ADD COLUMN admin_subjects JSONB NOT NULL DEFAULT '[]';

-- A user created on first login is identified by issuer+subject; its email
-- is an attribute the provider may not supply, or that another account
-- already holds. Such users store '' and '' is exempt from uniqueness.
DROP INDEX users_active_tenant_email_key;
CREATE UNIQUE INDEX users_active_tenant_email_key ON users (tenant_id, email)
    WHERE deleted_at IS NULL AND email <> '';
