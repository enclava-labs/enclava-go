// identity_repo.go implements auth.IdentityRepository over the migration-002
// identity schema. Every method carries a tenant_id predicate EXCEPT the two
// documented pre-authentication locators — FindKeyCandidates (bounded
// key-prefix scan) and GetSessionByTokenHash (unique token-hash lookup) —
// which must find the row before its tenant is known; the auth service
// verifies secret/expiry/revocation before trusting the row's tenant_id.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"enclava-go/internal/auth"
)

// IdentityRepo is the postgres-backed auth.IdentityRepository.
type IdentityRepo struct {
	db *sql.DB
}

// NewIdentityRepo wraps the shared pool in an IdentityRepository.
func NewIdentityRepo(db *DB) *IdentityRepo {
	return &IdentityRepo{db: db.SQL}
}

var _ auth.IdentityRepository = (*IdentityRepo)(nil)

// --- small row/arg helpers -------------------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func nullStr(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// jsonbArg keeps empty grant documents writable into NOT NULL JSONB columns.
func jsonbArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	return string(raw)
}

func scanRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return json.RawMessage{}
	}
	return raw
}

// scopesJSON stores []string scopes as a plain JSON array in the roles and
// service_accounts scopes JSONB columns.
func scopesJSON(scopes []string) (string, error) {
	if scopes == nil {
		return "[]", nil
	}
	b, err := json.Marshal(scopes)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// scopeSlice decodes the JSON-array scopes column; the '{}' default or a
// malformed value yields no scopes (deny by absence).
func scopeSlice(raw json.RawMessage) []string {
	var scopes []string
	if len(raw) > 0 && raw[0] == '[' {
		_ = json.Unmarshal(raw, &scopes)
	}
	return scopes
}

func nullRateLimit(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func rateLimitPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

// --- tenants ---------------------------------------------------------------

func (r *IdentityRepo) CreateTenant(ctx context.Context, slug, displayName string) (string, error) {
	var id string
	err := r.db.QueryRowContext(ctx,
		`INSERT INTO tenants (id, slug, display_name)
		 VALUES (gen_random_uuid(), $1, $2)
		 RETURNING id::text`,
		slug, displayName).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("create tenant: %w", err)
	}
	return id, nil
}

// --- roles -----------------------------------------------------------------

// allowlistDoc encodes a stored Allowlist as the canonical grant document;
// the slice item form is converted to the decode-canonical set
// EncodeAllowlist consumes, so every writer emits one document shape.
func allowlistDoc(a auth.Allowlist) string {
	items := make(map[string]struct{}, len(a.Items))
	for _, id := range a.Items {
		items[id] = struct{}{}
	}
	return string(auth.EncodeAllowlist(items, a.All))
}

// allowlistItems renders a decoded item set as the sorted slice the
// Allowlist storage type carries.
func allowlistItems(items map[string]struct{}) []string {
	out := make([]string, 0, len(items))
	for id := range items {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// roleGrantsDoc encodes a role's stored grant documents for the four NOT NULL
// grant columns; zero grants encode the explicit deny document.
func roleGrantsDoc(g auth.ResourceGrants) [4]string {
	return [4]string{
		allowlistDoc(g.Models),
		allowlistDoc(g.Endpoints),
		allowlistDoc(g.Assistants),
		allowlistDoc(g.ExtractTemplates),
	}
}

// scanRoleGrants decodes the four allowlist columns; malformed/absent values
// decode deny-by-default via DecodeAllowlist.
func scanRoleGrants(models, endpoints, assistants, templates json.RawMessage) auth.ResourceGrants {
	var g auth.ResourceGrants
	set, all := auth.DecodeAllowlist(scanRaw(models))
	g.Models = auth.Allowlist{Items: allowlistItems(set), All: all}
	set, all = auth.DecodeAllowlist(scanRaw(endpoints))
	g.Endpoints = auth.Allowlist{Items: allowlistItems(set), All: all}
	set, all = auth.DecodeAllowlist(scanRaw(assistants))
	g.Assistants = auth.Allowlist{Items: allowlistItems(set), All: all}
	set, all = auth.DecodeAllowlist(scanRaw(templates))
	g.ExtractTemplates = auth.Allowlist{Items: allowlistItems(set), All: all}
	return g
}

const roleGrantColumns = `allowed_models, allowed_endpoints, allowed_assistants, allowed_extract_templates`

func (r *IdentityRepo) CreateRole(ctx context.Context, tenantID string, role auth.Role) error {
	scopes, err := scopesJSON(role.Scopes)
	if err != nil {
		return fmt.Errorf("create role: marshal scopes: %w", err)
	}
	grants := roleGrantsDoc(role.Grants)
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO roles (tenant_id, id, name, scopes, `+roleGrantColumns+`)
		 VALUES ($1::uuid, $2, $3, $4::jsonb, $5::jsonb, $6::jsonb, $7::jsonb, $8::jsonb)`,
		tenantID, role.ID, role.Name, scopes,
		grants[0], grants[1], grants[2], grants[3])
	if err != nil {
		return fmt.Errorf("create role: %w", err)
	}
	return nil
}

func (r *IdentityRepo) AssignRole(ctx context.Context, tenantID, userID, roleID string) error {
	// Idempotent: re-assigning the same membership is a no-op, so the admin
	// API never reports a conflict for an already-true grant.
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO user_roles (tenant_id, user_id, role_id)
		 SELECT $1::uuid, $2, $3 FROM users
		 WHERE tenant_id = $1::uuid AND id = $2 AND deleted_at IS NULL
		 FOR UPDATE ON CONFLICT DO NOTHING`,
		tenantID, userID, roleID)
	if err != nil {
		return fmt.Errorf("assign role: %w", err)
	}
	return nil
}

func (r *IdentityRepo) RolesForUser(ctx context.Context, tenantID, userID string) ([]auth.Role, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT ro.id, ro.name, ro.scopes, `+roleGrantColumns+`, ro.created_at
		 FROM roles ro
		 JOIN user_roles ur
		   ON ur.tenant_id = ro.tenant_id AND ur.role_id = ro.id
		 WHERE ur.tenant_id = $1::uuid AND ur.user_id = $2
		 ORDER BY ro.id`,
		tenantID, userID)
	if err != nil {
		return nil, fmt.Errorf("roles for user: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []auth.Role
	for rows.Next() {
		var role auth.Role
		var raw json.RawMessage
		var models, endpoints, assistants, templates json.RawMessage
		if err := rows.Scan(&role.ID, &role.Name, &raw, &models, &endpoints, &assistants, &templates, &role.CreatedAt); err != nil {
			return nil, fmt.Errorf("roles for user: scan: %w", err)
		}
		role.Scopes = scopeSlice(raw)
		role.Grants = scanRoleGrants(models, endpoints, assistants, templates)
		out = append(out, role)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("roles for user: %w", err)
	}
	return out, nil
}

// ListRoles returns every role in tenant order — the administration list
// path (01-24); RolesForUser stays the per-user membership query.
func (r *IdentityRepo) ListRoles(ctx context.Context, tenantID string) ([]auth.Role, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, name, scopes, `+roleGrantColumns+`, created_at FROM roles
		 WHERE tenant_id = $1::uuid ORDER BY id`,
		tenantID)
	if err != nil {
		return nil, fmt.Errorf("list roles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []auth.Role
	for rows.Next() {
		var role auth.Role
		var raw json.RawMessage
		var models, endpoints, assistants, templates json.RawMessage
		if err := rows.Scan(&role.ID, &role.Name, &raw, &models, &endpoints, &assistants, &templates, &role.CreatedAt); err != nil {
			return nil, fmt.Errorf("list roles: scan: %w", err)
		}
		role.Scopes = scopeSlice(raw)
		role.Grants = scanRoleGrants(models, endpoints, assistants, templates)
		out = append(out, role)
	}
	return out, rows.Err()
}

// GetRole fetches one tenant-scoped role; auth.ErrNotFound when absent.
func (r *IdentityRepo) GetRole(ctx context.Context, tenantID, roleID string) (auth.Role, error) {
	var role auth.Role
	var raw json.RawMessage
	var models, endpoints, assistants, templates json.RawMessage
	err := r.db.QueryRowContext(ctx,
		`SELECT id, name, scopes, `+roleGrantColumns+`, created_at, updated_at FROM roles
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, roleID).Scan(&role.ID, &role.Name, &raw, &models, &endpoints, &assistants, &templates, &role.CreatedAt, &role.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.Role{}, auth.ErrNotFound
		}
		return auth.Role{}, fmt.Errorf("get role: %w", err)
	}
	role.Scopes = scopeSlice(raw)
	role.Grants = scanRoleGrants(models, endpoints, assistants, templates)
	return role, nil
}

// GetRoleByName fetches the role holding the tenant-unique name;
// auth.ErrNotFound when absent.
func (r *IdentityRepo) GetRoleByName(ctx context.Context, tenantID, name string) (auth.Role, error) {
	var id string
	err := r.db.QueryRowContext(ctx,
		`SELECT id FROM roles WHERE tenant_id = $1::uuid AND name = $2`,
		tenantID, name).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.Role{}, auth.ErrNotFound
		}
		return auth.Role{}, fmt.Errorf("get role by name: %w", err)
	}
	return r.GetRole(ctx, tenantID, id)
}

// RoleUsers lists the users a role is assigned to (tenant-scoped).
func (r *IdentityRepo) RoleUsers(ctx context.Context, tenantID, roleID string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT user_id FROM user_roles
		 WHERE tenant_id = $1::uuid AND role_id = $2 ORDER BY user_id`,
		tenantID, roleID)
	if err != nil {
		return nil, fmt.Errorf("role users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("role users: scan: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// --- atomic role administration writes --------------------------------------

// Sentinel outcomes of the role-administration writes, mapped by the HTTP
// layer: ErrStaleRole → 409 stale_role (client re-reads and retries),
// ErrLastAdmin → 409 last_admin, ErrRoleHasMembers → 409 role_has_members.
var (
	ErrStaleRole      = errors.New("identity: role changed since it was read")
	ErrLastAdmin      = errors.New("identity: write would remove the last usable platform.admin holder")
	ErrRoleHasMembers = errors.New("identity: role still has members")
)

// roleHasScope reports whether a decoded scopes list carries the scope.
func roleHasScope(scopes []string, scope string) bool {
	for _, s := range scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// lockTenantAuthority takes the tenant-scoped advisory lock every
// holder-removing identity write shares — one lock key per tenant, so
// concurrent role/user/key authority mutations serialize and the
// remaining-holder check and the mutation always commit together.
func lockTenantAuthority(ctx context.Context, tx *sql.Tx, tenantID string) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID); err != nil {
		return fmt.Errorf("tenant authority lock: %w", err)
	}
	return nil
}

// countAdminHoldersTx counts usable scope holders inside an open transaction
// — the in-transaction form of AdminHolderCounts with the contributions the
// pending write removes excluded: excludeRoleID removes a whole role's
// memberships, excludeRoleUserID one (role, user) pair, excludeUserID one
// user across all roles, excludeServiceAccountID one service account's keys.
func countAdminHoldersTx(ctx context.Context, tx *sql.Tx, tenantID, scope,
	excludeRoleID, excludeRoleUserID, excludeUserID, excludeServiceAccountID string) (int, error) {
	var users int
	err := tx.QueryRowContext(ctx, `
		SELECT count(DISTINCT ur.user_id) FROM user_roles ur
		JOIN roles ro ON ro.tenant_id = ur.tenant_id AND ro.id = ur.role_id
		JOIN users u ON u.tenant_id = ur.tenant_id AND u.id = ur.user_id
		WHERE ur.tenant_id = $1::uuid AND u.status = 'active' AND ro.scopes ? $2
		  AND NOT (ro.id = $3 AND ($4 = '' OR ur.user_id = $4))
		  AND NOT ($5 <> '' AND ur.user_id = $5)`,
		tenantID, scope, excludeRoleID, excludeRoleUserID, excludeUserID).Scan(&users)
	if err != nil {
		return 0, fmt.Errorf("count admin holders in tx: %w", err)
	}
	var keys int
	err = tx.QueryRowContext(ctx, `
		SELECT count(*) FROM api_keys k
		LEFT JOIN users u ON u.tenant_id = k.tenant_id AND u.id = k.owner_user_id
		LEFT JOIN service_accounts sa ON sa.tenant_id = k.tenant_id AND sa.id = k.service_account_id
		WHERE k.tenant_id = $1::uuid AND k.revoked_at IS NULL
		  AND (k.expires_at IS NULL OR k.expires_at > now())
		  AND COALESCE(k.scopes -> 'items', '[]'::jsonb) ? $2
		  AND COALESCE(u.status, sa.status, '') = 'active'
		  AND ($3 = '' OR COALESCE(k.service_account_id, '') <> $3)`,
		tenantID, scope, excludeServiceAccountID).Scan(&keys)
	if err != nil {
		return 0, fmt.Errorf("count admin keys in tx: %w", err)
	}
	return users + keys, nil
}

// scanRoleTx SELECTs one tenant role FOR UPDATE inside an open transaction —
// the authoritative read every role-administration write merges onto;
// auth.ErrNotFound when absent.
func scanRoleTx(ctx context.Context, tx *sql.Tx, tenantID, roleID string) (auth.Role, error) {
	var role auth.Role
	var raw json.RawMessage
	var models, endpoints, assistants, templates json.RawMessage
	err := tx.QueryRowContext(ctx,
		`SELECT id, name, scopes, `+roleGrantColumns+`, created_at, updated_at FROM roles
		 WHERE tenant_id = $1::uuid AND id = $2
		 FOR UPDATE`,
		tenantID, roleID).Scan(&role.ID, &role.Name, &raw, &models, &endpoints,
		&assistants, &templates, &role.CreatedAt, &role.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.Role{}, auth.ErrNotFound
		}
		return auth.Role{}, fmt.Errorf("lock role: %w", err)
	}
	role.Scopes = scopeSlice(raw)
	role.Grants = scanRoleGrants(models, endpoints, assistants, templates)
	return role, nil
}

// RoleUpdateDeltas carries a role PATCH's present fields — nil means the
// stored value is left unchanged, present-including-empty replaces. The HTTP
// request shape maps onto this in the handler; the merge itself happens
// against the stored row inside UpdateRoleAtomically. Grants are per KIND
// (09-07 contract): a nil kind delta leaves that stored grant unchanged, a
// non-nil — even empty — replaces it.
type RoleUpdateDeltas struct {
	Name             *string
	Scopes           *[]string
	Models           *auth.Allowlist
	Endpoints        *auth.Allowlist
	Assistants       *auth.Allowlist
	ExtractTemplates *auth.Allowlist
}

// UpdateRoleAtomically applies a role PATCH in one transaction: the
// tenant-scoped authority advisory lock serializes every holder-removing
// identity write; the stored role is re-read FOR UPDATE and the deltas merge
// onto it (nil = unchanged), so the authority-removal decision is derived
// from the commit-time row — never from the caller's pre-lock read. A row
// whose updated_at advanced past readVersion refuses with ErrStaleRole, so a
// delayed write can never overwrite a concurrent grant. When the merged
// scopes drop platform.admin, the remaining-holder count runs inside the
// same transaction and refuses with ErrLastAdmin unless another usable
// holder (another role assignment or a live key) remains — two concurrent
// removals cannot both pass the check and both commit.
func (r *IdentityRepo) UpdateRoleAtomically(ctx context.Context, tenantID, roleID string, deltas RoleUpdateDeltas, readVersion time.Time) (auth.Role, error) {
	var updated auth.Role
	err := WithTx(ctx, r.db, func(tx *sql.Tx) error {
		if err := lockTenantAuthority(ctx, tx, tenantID); err != nil {
			return err
		}
		stored, err := scanRoleTx(ctx, tx, tenantID, roleID)
		if err != nil {
			return err
		}
		if !readVersion.IsZero() && stored.UpdatedAt.After(readVersion) {
			return ErrStaleRole
		}
		merged := stored
		if deltas.Name != nil {
			merged.Name = *deltas.Name
		}
		if deltas.Scopes != nil {
			merged.Scopes = *deltas.Scopes
		}
		if deltas.Models != nil {
			merged.Grants.Models = *deltas.Models
		}
		if deltas.Endpoints != nil {
			merged.Grants.Endpoints = *deltas.Endpoints
		}
		if deltas.Assistants != nil {
			merged.Grants.Assistants = *deltas.Assistants
		}
		if deltas.ExtractTemplates != nil {
			merged.Grants.ExtractTemplates = *deltas.ExtractTemplates
		}
		if roleHasScope(stored.Scopes, auth.ScopePlatformAdmin) &&
			!roleHasScope(merged.Scopes, auth.ScopePlatformAdmin) {
			remaining, err := countAdminHoldersTx(ctx, tx, tenantID, auth.ScopePlatformAdmin, roleID, "", "", "")
			if err != nil {
				return err
			}
			if remaining == 0 {
				return ErrLastAdmin
			}
		}
		if err := updateRoleRowTx(ctx, tx, tenantID, merged); err != nil {
			return err
		}
		updated = merged
		return nil
	})
	if err != nil {
		return auth.Role{}, err
	}
	return updated, nil
}

// updateRoleRowTx persists one merged role row and bumps the version stamp.
func updateRoleRowTx(ctx context.Context, tx *sql.Tx, tenantID string, role auth.Role) error {
	scopes, err := scopesJSON(role.Scopes)
	if err != nil {
		return fmt.Errorf("update role: marshal scopes: %w", err)
	}
	grants := roleGrantsDoc(role.Grants)
	_, err = tx.ExecContext(ctx,
		`UPDATE roles
		 SET name = $3, scopes = $4::jsonb,
		     allowed_models = $5::jsonb, allowed_endpoints = $6::jsonb,
		     allowed_assistants = $7::jsonb, allowed_extract_templates = $8::jsonb,
		     updated_at = now()
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, role.ID, role.Name, scopes,
		grants[0], grants[1], grants[2], grants[3])
	if err != nil {
		return fmt.Errorf("update role: %w", err)
	}
	return nil
}

// DeleteRoleIfUnused deletes a memberless role in one transaction: the
// tenant authority lock plus the FOR UPDATE role read serialize against
// concurrent membership writes (user_roles' foreign key takes a key-share on
// the role row, which the locked read blocks), the NOT EXISTS delete is a
// single atomic statement, and a role carrying platform.admin refuses with
// ErrLastAdmin when no other usable holder would remain. Absent role →
// auth.ErrNotFound; membered role → ErrRoleHasMembers.
func (r *IdentityRepo) DeleteRoleIfUnused(ctx context.Context, tenantID, roleID string) error {
	return WithTx(ctx, r.db, func(tx *sql.Tx) error {
		if err := lockTenantAuthority(ctx, tx, tenantID); err != nil {
			return err
		}
		stored, err := scanRoleTx(ctx, tx, tenantID, roleID)
		if err != nil {
			return err
		}
		if roleHasScope(stored.Scopes, auth.ScopePlatformAdmin) {
			remaining, err := countAdminHoldersTx(ctx, tx, tenantID, auth.ScopePlatformAdmin, roleID, "", "", "")
			if err != nil {
				return err
			}
			if remaining == 0 {
				return ErrLastAdmin
			}
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM roles
			 WHERE tenant_id = $1::uuid AND id = $2
			   AND NOT EXISTS (SELECT 1 FROM user_roles
			                   WHERE tenant_id = $1::uuid AND role_id = $2)`,
			tenantID, roleID)
		if err != nil {
			return fmt.Errorf("delete role: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return ErrRoleHasMembers
		}
		return nil
	})
}

// UnassignRoleAtomically removes one membership under the tenant authority
// lock; when the role carries platform.admin the remaining-holder count runs
// inside the same transaction and refuses with ErrLastAdmin — the check and
// the delete commit together, so a concurrent role edit cannot strand the
// tenant between them.
func (r *IdentityRepo) UnassignRoleAtomically(ctx context.Context, tenantID, userID, roleID string) error {
	return WithTx(ctx, r.db, func(tx *sql.Tx) error {
		if err := lockTenantAuthority(ctx, tx, tenantID); err != nil {
			return err
		}
		stored, err := scanRoleTx(ctx, tx, tenantID, roleID)
		if err != nil {
			return err
		}
		if roleHasScope(stored.Scopes, auth.ScopePlatformAdmin) {
			remaining, err := countAdminHoldersTx(ctx, tx, tenantID, auth.ScopePlatformAdmin, roleID, userID, "", "")
			if err != nil {
				return err
			}
			if remaining == 0 {
				return ErrLastAdmin
			}
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM user_roles
			 WHERE tenant_id = $1::uuid AND user_id = $2 AND role_id = $3`,
			tenantID, userID, roleID); err != nil {
			return fmt.Errorf("unassign role: %w", err)
		}
		return nil
	})
}

// SetUserStatusAtomically updates one user's status under the tenant
// authority lock; a deactivation refuses with ErrLastAdmin when the user is
// the last usable platform.admin holder — the holder count and the status
// write commit together.
func (r *IdentityRepo) SetUserStatusAtomically(ctx context.Context, tenantID, userID, status string) error {
	return WithTx(ctx, r.db, func(tx *sql.Tx) error {
		if err := lockTenantAuthority(ctx, tx, tenantID); err != nil {
			return err
		}
		if status != "active" {
			remaining, err := countAdminHoldersTx(ctx, tx, tenantID, auth.ScopePlatformAdmin, "", "", userID, "")
			if err != nil {
				return err
			}
			if remaining == 0 {
				return ErrLastAdmin
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET status = $3
			 WHERE tenant_id = $1::uuid AND id = $2 AND deleted_at IS NULL`,
			tenantID, userID, status); err != nil {
			return fmt.Errorf("update user status: %w", err)
		}
		return nil
	})
}

// DeleteUserAtomically removes a user from active identity while retaining history.
func (r *IdentityRepo) DeleteUserAtomically(ctx context.Context, tenantID, userID string) error {
	return WithTx(ctx, r.db, func(tx *sql.Tx) error {
		if err := lockTenantAuthority(ctx, tx, tenantID); err != nil {
			return err
		}
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM users
			WHERE tenant_id = $1::uuid AND id = $2 AND deleted_at IS NULL FOR UPDATE`,
			tenantID, userID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock user for deletion: %w", err)
		}
		if status == "active" {
			var isAdmin bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM user_roles ur JOIN roles ro
				ON ro.tenant_id = ur.tenant_id AND ro.id = ur.role_id
				WHERE ur.tenant_id = $1::uuid AND ur.user_id = $2 AND (ro.scopes ? $3 OR ro.scopes ? '*')
			)`, tenantID, userID, auth.ScopePlatformAdmin).Scan(&isAdmin)
			if err != nil {
				return fmt.Errorf("check user admin role: %w", err)
			}
			if isAdmin {
				var others bool
				err = tx.QueryRowContext(ctx, `SELECT EXISTS (
					SELECT 1 FROM user_roles ur JOIN roles ro
					ON ro.tenant_id = ur.tenant_id AND ro.id = ur.role_id
					JOIN users u ON u.tenant_id = ur.tenant_id AND u.id = ur.user_id
					WHERE ur.tenant_id = $1::uuid AND ur.user_id <> $2
					  AND u.status = 'active' AND u.deleted_at IS NULL AND (ro.scopes ? $3 OR ro.scopes ? '*')
				)`, tenantID, userID, auth.ScopePlatformAdmin).Scan(&others)
				if err != nil {
					return fmt.Errorf("check remaining admins: %w", err)
				}
				if !others {
					return ErrLastAdmin
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET status = 'disabled', deleted_at = now()
			WHERE tenant_id = $1::uuid AND id = $2`, tenantID, userID); err != nil {
			return fmt.Errorf("delete user: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = now(), revoke_reason = 'user_deleted'
			WHERE tenant_id = $1::uuid AND user_id = $2 AND revoked_at IS NULL`, tenantID, userID); err != nil {
			return fmt.Errorf("revoke deleted user sessions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET revoked_at = now()
			WHERE tenant_id = $1::uuid AND owner_user_id = $2 AND revoked_at IS NULL`, tenantID, userID); err != nil {
			return fmt.Errorf("revoke deleted user keys: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_roles
			WHERE tenant_id = $1::uuid AND user_id = $2`, tenantID, userID); err != nil {
			return fmt.Errorf("remove deleted user roles: %w", err)
		}
		return nil
	})
}

// SetServiceAccountStatusAtomically updates one service account's status
// under the tenant authority lock; a deactivation refuses with ErrLastAdmin
// when the account's keys are the last usable platform.admin holders.
func (r *IdentityRepo) SetServiceAccountStatusAtomically(ctx context.Context, tenantID, id, status string) error {
	return WithTx(ctx, r.db, func(tx *sql.Tx) error {
		if err := lockTenantAuthority(ctx, tx, tenantID); err != nil {
			return err
		}
		if status != "active" {
			remaining, err := countAdminHoldersTx(ctx, tx, tenantID, auth.ScopePlatformAdmin, "", "", "", id)
			if err != nil {
				return err
			}
			if remaining == 0 {
				return ErrLastAdmin
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE service_accounts SET status = $3
			 WHERE tenant_id = $1::uuid AND id = $2`,
			tenantID, id, status); err != nil {
			return fmt.Errorf("update service account status: %w", err)
		}
		return nil
	})
}

// --- users -----------------------------------------------------------------

const userColumns = `id, tenant_id::text, email, display_name, status, team,
	password_hash, password_set_at, last_login_at, created_at`

func scanUser(row rowScanner) (auth.User, error) {
	var u auth.User
	var passwordHash sql.NullString
	err := row.Scan(&u.ID, &u.TenantID, &u.Email, &u.DisplayName, &u.Status,
		&u.Team, &passwordHash, &u.PasswordSetAt, &u.LastLoginAt, &u.CreatedAt)
	if err != nil {
		return auth.User{}, err
	}
	u.PasswordHash = passwordHash.String
	return u, nil
}

func (r *IdentityRepo) CreateUser(ctx context.Context, tenantID string, u auth.User) error {
	status := u.Status
	if status == "" {
		status = "active"
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO users
		 (tenant_id, id, email, display_name, status, team,
		  password_hash, password_set_at, last_login_at)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)`,
		tenantID, u.ID, u.Email, u.DisplayName, status, u.Team,
		nullStr(u.PasswordHash), u.PasswordSetAt, u.LastLoginAt)
	if err != nil {
		return fmt.Errorf("create user: %w", err)
	}
	return nil
}

// CreateUserWithRoles writes the user row and its initial memberships in one
// transaction: every role id is checked inside the transaction first, so an
// unknown role returns auth.ErrNotFound and a rolled-back attempt leaves no
// user behind (ADM-I01). RETURNING fills the stored created_at.
func (r *IdentityRepo) CreateUserWithRoles(ctx context.Context, tenantID string, u auth.User, roleIDs []string) (auth.User, error) {
	return r.createUser(ctx, tenantID, u, roleIDs, nil)
}

// CreateUserWithIdentity is CreateUserWithRoles with the user's external
// issuer+subject link written in the same transaction — a taken
// issuer+subject rolls the user back.
func (r *IdentityRepo) CreateUserWithIdentity(ctx context.Context, tenantID string, u auth.User, roleIDs []string, a auth.AuthIdentity) (auth.User, error) {
	return r.createUser(ctx, tenantID, u, roleIDs, &a)
}

func (r *IdentityRepo) createUser(ctx context.Context, tenantID string, u auth.User, roleIDs []string, identity *auth.AuthIdentity) (auth.User, error) {
	status := u.Status
	if status == "" {
		status = "active"
	}
	var created auth.User
	err := WithTx(ctx, r.db, func(tx *sql.Tx) error {
		for _, roleID := range roleIDs {
			var exists bool
			if err := tx.QueryRowContext(ctx,
				`SELECT EXISTS(SELECT 1 FROM roles WHERE tenant_id = $1::uuid AND id = $2)`,
				tenantID, roleID).Scan(&exists); err != nil {
				return fmt.Errorf("check role %s: %w", roleID, err)
			}
			if !exists {
				return auth.ErrNotFound
			}
		}
		row, err := scanUser(tx.QueryRowContext(ctx,
			`INSERT INTO users
			 (tenant_id, id, email, display_name, status, team,
			  password_hash, password_set_at, last_login_at)
			 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
			 RETURNING `+userColumns,
			tenantID, u.ID, u.Email, u.DisplayName, status, u.Team,
			nullStr(u.PasswordHash), u.PasswordSetAt, u.LastLoginAt))
		if err != nil {
			return fmt.Errorf("create user: %w", err)
		}
		for _, roleID := range roleIDs {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO user_roles (tenant_id, user_id, role_id)
				 VALUES ($1::uuid, $2, $3) ON CONFLICT DO NOTHING`,
				tenantID, u.ID, roleID); err != nil {
				return fmt.Errorf("assign role %s: %w", roleID, err)
			}
		}
		if identity != nil {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO auth_identities
				 (tenant_id, id, user_id, issuer, subject, linked_at, linked_by_user_id)
				 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)`,
				tenantID, identity.ID, u.ID, identity.Issuer, identity.Subject,
				identity.LinkedAt, nullStr(identity.LinkedByUserID)); err != nil {
				return fmt.Errorf("record auth identity: %w", err)
			}
		}
		created = row
		return nil
	})
	if err != nil {
		return auth.User{}, err
	}
	return created, nil
}

// UpdateUserTeam rewrites the free-form team label (empty clears it — "No
// team" is a first-class state); the label is trimmed and length-capped by
// the HTTP layer before it reaches the store.
func (r *IdentityRepo) UpdateUserTeam(ctx context.Context, tenantID, userID, team string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE users SET team = $3
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, userID, team)
	if err != nil {
		return fmt.Errorf("update user team: %w", err)
	}
	return nil
}

func (r *IdentityRepo) GetUser(ctx context.Context, tenantID, userID string) (auth.User, error) {
	u, err := scanUser(r.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users
		 WHERE tenant_id = $1::uuid AND id = $2 AND deleted_at IS NULL`,
		tenantID, userID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.User{}, auth.ErrNotFound
		}
		return auth.User{}, fmt.Errorf("get user: %w", err)
	}
	return u, nil
}

func (r *IdentityRepo) GetUserByEmail(ctx context.Context, tenantID, email string) (auth.User, error) {
	u, err := scanUser(r.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users
		 WHERE tenant_id = $1::uuid AND email = $2 AND deleted_at IS NULL`,
		tenantID, email))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.User{}, auth.ErrNotFound
		}
		return auth.User{}, fmt.Errorf("get user by email: %w", err)
	}
	return u, nil
}

func (r *IdentityRepo) UpdateUserStatus(ctx context.Context, tenantID, userID, status string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE users SET status = $3
		 WHERE tenant_id = $1::uuid AND id = $2 AND deleted_at IS NULL`,
		tenantID, userID, status)
	if err != nil {
		return fmt.Errorf("update user status: %w", err)
	}
	return nil
}

func (r *IdentityRepo) SetPassword(ctx context.Context, tenantID, userID, hash string, at time.Time) error {
	return r.SetPasswordAndRevokeSessions(ctx, tenantID, userID, hash, at, "")
}

func (r *IdentityRepo) SetPasswordAndRevokeSessions(ctx context.Context, tenantID, userID, hash string, at time.Time, keepSessionID string) error {
	return WithTx(ctx, r.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx,
			`UPDATE users SET password_hash = $3, password_set_at = $4
			 WHERE tenant_id = $1::uuid AND id = $2 AND deleted_at IS NULL`,
			tenantID, userID, hash, at)
		if err != nil {
			return fmt.Errorf("set password: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("set password: %w", err)
		}
		if n == 0 {
			return auth.ErrNotFound
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE sessions SET revoked_at = $3, revoke_reason = 'password_changed'
			 WHERE tenant_id = $1::uuid AND user_id = $2 AND revoked_at IS NULL AND id <> $4`,
			tenantID, userID, at, keepSessionID)
		if err != nil {
			return fmt.Errorf("revoke sessions after password change: %w", err)
		}
		return nil
	})
}

func (r *IdentityRepo) TouchLastLogin(ctx context.Context, tenantID, userID string, at time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE users SET last_login_at = $3
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, userID, at)
	if err != nil {
		return fmt.Errorf("touch last login: %w", err)
	}
	return nil
}

// ListUsers returns every tenant user for the administration list path.
func (r *IdentityRepo) ListUsers(ctx context.Context, tenantID string) ([]auth.User, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+userColumns+` FROM users
		 WHERE tenant_id = $1::uuid AND deleted_at IS NULL ORDER BY id`,
		tenantID)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []auth.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("list users: scan: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// --- service accounts ------------------------------------------------------

func (r *IdentityRepo) CreateServiceAccount(ctx context.Context, tenantID string, sa auth.ServiceAccount) error {
	scopes, err := scopesJSON(sa.Scopes)
	if err != nil {
		return fmt.Errorf("create service account: marshal scopes: %w", err)
	}
	status := sa.Status
	if status == "" {
		status = "active"
	}
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO service_accounts (tenant_id, id, name, scopes, status)
		 VALUES ($1::uuid, $2, $3, $4::jsonb, $5)`,
		tenantID, sa.ID, sa.Name, scopes, status)
	if err != nil {
		return fmt.Errorf("create service account: %w", err)
	}
	return nil
}

func (r *IdentityRepo) GetServiceAccount(ctx context.Context, tenantID, id string) (auth.ServiceAccount, error) {
	var sa auth.ServiceAccount
	var raw json.RawMessage
	err := r.db.QueryRowContext(ctx,
		`SELECT id, tenant_id::text, name, scopes, status, created_at
		 FROM service_accounts
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id).
		Scan(&sa.ID, &sa.TenantID, &sa.Name, &raw, &sa.Status, &sa.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.ServiceAccount{}, auth.ErrNotFound
		}
		return auth.ServiceAccount{}, fmt.Errorf("get service account: %w", err)
	}
	sa.Scopes = scopeSlice(raw)
	return sa, nil
}

func (r *IdentityRepo) UpdateServiceAccountStatus(ctx context.Context, tenantID, id, status string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE service_accounts SET status = $3
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id, status)
	if err != nil {
		return fmt.Errorf("update service account status: %w", err)
	}
	return nil
}

// ListServiceAccounts returns every tenant service account (admin list).
func (r *IdentityRepo) ListServiceAccounts(ctx context.Context, tenantID string) ([]auth.ServiceAccount, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, tenant_id::text, name, scopes, status, created_at
		 FROM service_accounts
		 WHERE tenant_id = $1::uuid ORDER BY id`,
		tenantID)
	if err != nil {
		return nil, fmt.Errorf("list service accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []auth.ServiceAccount
	for rows.Next() {
		var sa auth.ServiceAccount
		var raw json.RawMessage
		if err := rows.Scan(&sa.ID, &sa.TenantID, &sa.Name, &raw, &sa.Status, &sa.CreatedAt); err != nil {
			return nil, fmt.Errorf("list service accounts: scan: %w", err)
		}
		sa.Scopes = scopeSlice(raw)
		out = append(out, sa)
	}
	return out, rows.Err()
}

// --- API keys --------------------------------------------------------------

//nolint:gosec // column list constant, not credentials
const apiKeyColumns = `id, tenant_id::text, owner_user_id, service_account_id,
	name, key_prefix, key_hash, key_hash_algo, scopes, allowed_models,
	allowed_extract_templates, allowed_chatbots, allowed_agents,
	allowed_endpoints, allowed_ips,
	rate_limit_per_minute, rate_limit_per_hour, rate_limit_per_day,
	expires_at, revoked_at, last_used_at, created_at`

// scanAPIKey reads an api_keys row in apiKeyColumns order. IsActive is derived
// from revoked_at — there is no is_active column.
func scanAPIKey(row rowScanner) (auth.APIKeyRecord, error) {
	var k auth.APIKeyRecord
	var owner, sa sql.NullString
	var perMin, perHour, perDay sql.NullInt64
	err := row.Scan(&k.ID, &k.TenantID, &owner, &sa,
		&k.Name, &k.KeyPrefix, &k.KeyHash, &k.KeyHashAlgo, &k.Scopes,
		&k.AllowedModels, &k.AllowedTemplates, &k.AllowedChatbots,
		&k.AllowedAgents, &k.AllowedEndpoints, &k.AllowedIPs,
		&perMin, &perHour, &perDay,
		&k.ExpiresAt, &k.RevokedAt, &k.LastUsedAt, &k.CreatedAt)
	if err != nil {
		return auth.APIKeyRecord{}, err
	}
	k.OwnerUserID = owner.String
	k.ServiceAccountID = sa.String
	k.Scopes = scanRaw(k.Scopes)
	k.AllowedModels = scanRaw(k.AllowedModels)
	k.AllowedTemplates = scanRaw(k.AllowedTemplates)
	k.AllowedChatbots = scanRaw(k.AllowedChatbots)
	k.AllowedAgents = scanRaw(k.AllowedAgents)
	k.AllowedEndpoints = scanRaw(k.AllowedEndpoints)
	k.AllowedIPs = scanRaw(k.AllowedIPs)
	k.RateLimitPerMinute = rateLimitPtr(perMin)
	k.RateLimitPerHour = rateLimitPtr(perHour)
	k.RateLimitPerDay = rateLimitPtr(perDay)
	k.IsActive = k.RevokedAt == nil
	return k, nil
}

func (r *IdentityRepo) CreateAPIKey(ctx context.Context, tenantID string, k auth.APIKeyRecord) error {
	result, err := r.db.ExecContext(ctx,
		`INSERT INTO api_keys
		 (tenant_id, id, owner_user_id, service_account_id, name,
		  key_prefix, key_hash, key_hash_algo, scopes, allowed_models,
		  allowed_extract_templates, allowed_chatbots, allowed_agents,
		  allowed_endpoints, allowed_ips,
		  rate_limit_per_minute, rate_limit_per_hour, rate_limit_per_day,
		  expires_at, revoked_at, last_used_at)
		 SELECT $1::uuid, $2, $3, $4, $5,
		  $6, $7, $8, $9::jsonb, $10::jsonb,
		  $11::jsonb, $12::jsonb, $13::jsonb,
		  $14::jsonb, $15::jsonb,
		  $16::bigint, $17::bigint, $18::bigint, $19::timestamptz, $20::timestamptz, $21::timestamptz
		 WHERE $3::text IS NULL OR EXISTS (
		  SELECT 1 FROM users WHERE tenant_id = $1::uuid AND id = $3
		  AND deleted_at IS NULL FOR UPDATE)`,
		tenantID, k.ID, nullStr(k.OwnerUserID), nullStr(k.ServiceAccountID), k.Name,
		k.KeyPrefix, k.KeyHash, k.KeyHashAlgo, jsonbArg(k.Scopes), jsonbArg(k.AllowedModels),
		jsonbArg(k.AllowedTemplates), jsonbArg(k.AllowedChatbots), jsonbArg(k.AllowedAgents),
		jsonbArg(k.AllowedEndpoints), jsonbArg(k.AllowedIPs),
		nullRateLimit(k.RateLimitPerMinute), nullRateLimit(k.RateLimitPerHour),
		nullRateLimit(k.RateLimitPerDay),
		k.ExpiresAt, k.RevokedAt, k.LastUsedAt)
	if err != nil {
		return fmt.Errorf("create api key: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("create api key: %w", err)
	} else if n == 0 {
		return auth.ErrNotFound
	}
	return nil
}

func (r *IdentityRepo) GetAPIKey(ctx context.Context, tenantID, id string) (auth.APIKeyRecord, error) {
	k, err := scanAPIKey(r.db.QueryRowContext(ctx,
		`SELECT `+apiKeyColumns+` FROM api_keys
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.APIKeyRecord{}, auth.ErrNotFound
		}
		return auth.APIKeyRecord{}, fmt.Errorf("get api key: %w", err)
	}
	return k, nil
}

func (r *IdentityRepo) ListAPIKeys(ctx context.Context, tenantID string) ([]auth.APIKeyRecord, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+apiKeyColumns+` FROM api_keys
		 WHERE tenant_id = $1::uuid
		 ORDER BY created_at, id`,
		tenantID)
	if err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []auth.APIKeyRecord
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, fmt.Errorf("list api keys: scan: %w", err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	return out, nil
}

func (r *IdentityRepo) UpdateAPIKey(ctx context.Context, tenantID string, k auth.APIKeyRecord) error {
	// revoked_at IS NULL is the active flag: activating clears it, deactivating
	// stamps it (preserving a caller-supplied revocation time when present).
	var revokedAt *time.Time
	switch {
	case k.IsActive:
		revokedAt = nil
	case k.RevokedAt != nil:
		revokedAt = k.RevokedAt
	default:
		now := time.Now().UTC()
		revokedAt = &now
	}
	_, err := r.db.ExecContext(ctx,
		`UPDATE api_keys SET
		  name = $3, scopes = $4::jsonb, allowed_models = $5::jsonb,
		  allowed_extract_templates = $6::jsonb, allowed_chatbots = $7::jsonb,
		  allowed_agents = $8::jsonb, allowed_endpoints = $9::jsonb,
		  allowed_ips = $10::jsonb,
		  rate_limit_per_minute = $11, rate_limit_per_hour = $12,
		  rate_limit_per_day = $13, expires_at = $14, revoked_at = $15
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, k.ID,
		k.Name, jsonbArg(k.Scopes), jsonbArg(k.AllowedModels),
		jsonbArg(k.AllowedTemplates), jsonbArg(k.AllowedChatbots),
		jsonbArg(k.AllowedAgents), jsonbArg(k.AllowedEndpoints),
		jsonbArg(k.AllowedIPs),
		nullRateLimit(k.RateLimitPerMinute), nullRateLimit(k.RateLimitPerHour),
		nullRateLimit(k.RateLimitPerDay), k.ExpiresAt, revokedAt)
	if err != nil {
		return fmt.Errorf("update api key: %w", err)
	}
	return nil
}

func (r *IdentityRepo) RevokeAPIKey(ctx context.Context, tenantID, id string, at time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE api_keys SET revoked_at = $3
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id, at)
	if err != nil {
		return fmt.Errorf("revoke api key: %w", err)
	}
	return nil
}

func (r *IdentityRepo) TouchAPIKeyUsage(ctx context.Context, tenantID, id string, at time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE api_keys SET last_used_at = $3
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id, at)
	if err != nil {
		return fmt.Errorf("touch api key usage: %w", err)
	}
	return nil
}

// SetAPIKeySecret rotates the stored secret material without touching the
// grant columns — the admin regenerate path (not on IdentityRepository;
// key rotation is an httpx admin concern).
func (r *IdentityRepo) SetAPIKeySecret(ctx context.Context, tenantID, id, prefix, hash, algo string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE api_keys SET key_prefix = $3, key_hash = $4, key_hash_algo = $5
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id, prefix, hash, algo)
	if err != nil {
		return fmt.Errorf("set api key secret: %w", err)
	}
	return nil
}

// FindKeyCandidates is a pre-authentication locator: the key is matched by
// the digests the presented secret produces under every hash algorithm, so
// no tenant can crowd another's key out of a bounded prefix window. The
// service still verifies the secret, expiry and revocation before trusting
// the row's tenant_id.
func (r *IdentityRepo) FindKeyCandidates(ctx context.Context, prefix string, digests []string) ([]auth.APIKeyRecord, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+apiKeyColumns+` FROM api_keys
		 WHERE key_prefix = $1 AND key_hash = ANY($2) AND revoked_at IS NULL`,
		prefix, digests)
	if err != nil {
		return nil, fmt.Errorf("find key candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []auth.APIKeyRecord
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, fmt.Errorf("find key candidates: scan: %w", err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("find key candidates: %w", err)
	}
	return out, nil
}

// --- sessions --------------------------------------------------------------

const sessionColumns = `id, tenant_id::text, user_id, token_hash, csrf_token,
	created_at, expires_at, idle_expires_at, revoked_at, revoke_reason`

func scanSession(row rowScanner) (auth.Session, error) {
	var s auth.Session
	var reason sql.NullString
	err := row.Scan(&s.ID, &s.TenantID, &s.UserID, &s.TokenHash, &s.CSRFToken,
		&s.CreatedAt, &s.ExpiresAt, &s.IdleExpiresAt, &s.RevokedAt, &reason)
	if err != nil {
		return auth.Session{}, err
	}
	s.RevokeReason = reason.String
	return s, nil
}

func (r *IdentityRepo) CreateSession(ctx context.Context, tenantID string, s auth.Session) error {
	result, err := r.db.ExecContext(ctx,
		`INSERT INTO sessions
		 (tenant_id, id, user_id, token_hash, csrf_token,
		  expires_at, idle_expires_at, revoked_at, revoke_reason)
		 SELECT $1::uuid, $2, $3, $4, $5, $6::timestamptz, $7::timestamptz, $8::timestamptz, $9 FROM users
		 WHERE tenant_id = $1::uuid AND id = $3 AND deleted_at IS NULL FOR UPDATE`,
		tenantID, s.ID, s.UserID, s.TokenHash, s.CSRFToken,
		s.ExpiresAt, s.IdleExpiresAt, s.RevokedAt, nullStr(s.RevokeReason))
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("create session: %w", err)
	} else if n == 0 {
		return auth.ErrNotFound
	}
	return nil
}

func (r *IdentityRepo) GetSession(ctx context.Context, tenantID, id string) (auth.Session, error) {
	s, err := scanSession(r.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+` FROM sessions
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.Session{}, auth.ErrNotFound
		}
		return auth.Session{}, fmt.Errorf("get session: %w", err)
	}
	return s, nil
}

// GetSessionByTokenHash is a pre-authentication locator: token_hash is UNIQUE,
// so this looks up the row across ALL tenants. The service verifies expiry,
// idle timeout and revocation before trusting the row's tenant_id.
func (r *IdentityRepo) GetSessionByTokenHash(ctx context.Context, tokenHash string) (auth.Session, error) {
	s, err := scanSession(r.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+` FROM sessions
		 WHERE token_hash = $1`,
		tokenHash))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.Session{}, auth.ErrNotFound
		}
		return auth.Session{}, fmt.Errorf("get session by token hash: %w", err)
	}
	return s, nil
}

func (r *IdentityRepo) TouchSession(ctx context.Context, tenantID, id string, idleUntil time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE sessions SET idle_expires_at = $3
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id, idleUntil)
	if err != nil {
		return fmt.Errorf("touch session: %w", err)
	}
	return nil
}

func (r *IdentityRepo) RevokeSession(ctx context.Context, tenantID, id string, at time.Time, reason string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = $3, revoke_reason = $4
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id, at, nullStr(reason))
	if err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

func (r *IdentityRepo) RevokeUserSessions(ctx context.Context, tenantID, userID string, at time.Time, reason string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = $3, revoke_reason = $4
		 WHERE tenant_id = $1::uuid AND user_id = $2 AND revoked_at IS NULL`,
		tenantID, userID, at, nullStr(reason))
	if err != nil {
		return fmt.Errorf("revoke user sessions: %w", err)
	}
	return nil
}

// ListSessionsForUser returns a user's sessions for the session-management
// path; callers redact token/csrf before rendering.
func (r *IdentityRepo) ListSessionsForUser(ctx context.Context, tenantID, userID string) ([]auth.Session, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+sessionColumns+` FROM sessions
		 WHERE tenant_id = $1::uuid AND user_id = $2 ORDER BY created_at`,
		tenantID, userID)
	if err != nil {
		return nil, fmt.Errorf("list sessions for user: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []auth.Session
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("list sessions for user: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// --- external identities ---------------------------------------------------

func (r *IdentityRepo) RecordAuthIdentity(ctx context.Context, tenantID string, a auth.AuthIdentity) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO auth_identities
		 (tenant_id, id, user_id, issuer, subject, linked_at, linked_by_user_id)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)`,
		tenantID, a.ID, a.UserID, a.Issuer, a.Subject,
		a.LinkedAt, nullStr(a.LinkedByUserID))
	if err != nil {
		return fmt.Errorf("record auth identity: %w", err)
	}
	return nil
}

func (r *IdentityRepo) GetAuthIdentity(ctx context.Context, tenantID, issuer, subject string) (auth.AuthIdentity, error) {
	var a auth.AuthIdentity
	var linkedBy sql.NullString
	err := r.db.QueryRowContext(ctx,
		`SELECT id, user_id, issuer, subject, linked_at, linked_by_user_id
		 FROM auth_identities
		 WHERE tenant_id = $1::uuid AND issuer = $2 AND subject = $3`,
		tenantID, issuer, subject).
		Scan(&a.ID, &a.UserID, &a.Issuer, &a.Subject, &a.LinkedAt, &linkedBy)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.AuthIdentity{}, auth.ErrNotFound
		}
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.AuthIdentity{}, auth.ErrNotFound
		}
		return auth.AuthIdentity{}, fmt.Errorf("get auth identity: %w", err)
	}
	a.LinkedByUserID = linkedBy.String
	return a, nil
}

// ListAuthIdentitiesForUser returns a user's external issuer+subject links.
func (r *IdentityRepo) ListAuthIdentitiesForUser(ctx context.Context, tenantID, userID string) ([]auth.AuthIdentity, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, user_id, issuer, subject, linked_at, linked_by_user_id
		 FROM auth_identities
		 WHERE tenant_id = $1::uuid AND user_id = $2 ORDER BY id`,
		tenantID, userID)
	if err != nil {
		return nil, fmt.Errorf("list auth identities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []auth.AuthIdentity
	for rows.Next() {
		var a auth.AuthIdentity
		var linkedBy sql.NullString
		if err := rows.Scan(&a.ID, &a.UserID, &a.Issuer, &a.Subject, &a.LinkedAt, &linkedBy); err != nil {
			return nil, fmt.Errorf("list auth identities: scan: %w", err)
		}
		a.LinkedByUserID = linkedBy.String
		out = append(out, a)
	}
	return out, rows.Err()
}

// AdminHolderCounts backs the last-administrator lockout guard: it reports
// the active users carrying the scope through a role and the active keys
// carrying it directly. A disabled user cannot authenticate, so only
// status='active' users count.
func (r *IdentityRepo) AdminHolderCounts(ctx context.Context, tenantID, scope string) (adminUsers []string, adminKeys []string, err error) {
	userRows, err := r.db.QueryContext(ctx,
		`SELECT DISTINCT ur.user_id FROM user_roles ur
		 JOIN roles ro ON ro.tenant_id = ur.tenant_id AND ro.id = ur.role_id
		 JOIN users u ON u.tenant_id = ur.tenant_id AND u.id = ur.user_id
		 WHERE ur.tenant_id = $1::uuid AND u.status = 'active'
		   AND ro.scopes ? $2`,
		tenantID, scope)
	if err != nil {
		return nil, nil, fmt.Errorf("count admin users: %w", err)
	}
	defer func() { _ = userRows.Close() }()
	for userRows.Next() {
		var id string
		if err := userRows.Scan(&id); err != nil {
			return nil, nil, fmt.Errorf("count admin users: scan: %w", err)
		}
		adminUsers = append(adminUsers, id)
	}
	if err := userRows.Err(); err != nil {
		return nil, nil, err
	}
	// A key counts only while it can actually authenticate: active row and
	// an active owner user or service account.
	keyRows, err := r.db.QueryContext(ctx,
		`SELECT k.id FROM api_keys k
		 LEFT JOIN users u ON u.tenant_id = k.tenant_id AND u.id = k.owner_user_id
		 LEFT JOIN service_accounts sa ON sa.tenant_id = k.tenant_id AND sa.id = k.service_account_id
		 WHERE k.tenant_id = $1::uuid AND k.revoked_at IS NULL
		   AND (k.expires_at IS NULL OR k.expires_at > now())
		   AND COALESCE(k.scopes -> 'items', '[]'::jsonb) ? $2
		   AND COALESCE(u.status, sa.status, '') = 'active'`,
		tenantID, scope)
	if err != nil {
		return nil, nil, fmt.Errorf("count admin keys: %w", err)
	}
	defer func() { _ = keyRows.Close() }()
	for keyRows.Next() {
		var id string
		if err := keyRows.Scan(&id); err != nil {
			return nil, nil, fmt.Errorf("count admin keys: scan: %w", err)
		}
		adminKeys = append(adminKeys, id)
	}
	if err := keyRows.Err(); err != nil {
		return nil, nil, err
	}
	return adminUsers, adminKeys, nil
}

// --- delegations -----------------------------------------------------------

const delegationColumns = `id, tenant_id::text, delegator_user_id,
	delegate_service_account_id, allowed_scopes, allowed_collections,
	expires_at, revoked_at, created_at`

func scanDelegation(row rowScanner) (auth.Delegation, error) {
	var d auth.Delegation
	err := row.Scan(&d.ID, &d.TenantID, &d.DelegatorUserID,
		&d.DelegateServiceAccountID, &d.AllowedScopes, &d.AllowedCollections,
		&d.ExpiresAt, &d.RevokedAt, &d.CreatedAt)
	if err != nil {
		return auth.Delegation{}, err
	}
	d.AllowedScopes = scanRaw(d.AllowedScopes)
	d.AllowedCollections = scanRaw(d.AllowedCollections)
	return d, nil
}

func (r *IdentityRepo) CreateDelegation(ctx context.Context, tenantID string, d auth.Delegation) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO delegations
		 (tenant_id, id, delegator_user_id, delegate_service_account_id,
		  allowed_scopes, allowed_collections, expires_at, revoked_at)
		 VALUES ($1::uuid, $2, $3, $4, $5::jsonb, $6::jsonb, $7, $8)`,
		tenantID, d.ID, d.DelegatorUserID, d.DelegateServiceAccountID,
		jsonbArg(d.AllowedScopes), jsonbArg(d.AllowedCollections),
		d.ExpiresAt, d.RevokedAt)
	if err != nil {
		return fmt.Errorf("create delegation: %w", err)
	}
	return nil
}

func (r *IdentityRepo) GetDelegation(ctx context.Context, tenantID, id string) (auth.Delegation, error) {
	d, err := scanDelegation(r.db.QueryRowContext(ctx,
		`SELECT `+delegationColumns+` FROM delegations
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.Delegation{}, auth.ErrNotFound
		}
		return auth.Delegation{}, fmt.Errorf("get delegation: %w", err)
	}
	return d, nil
}

func (r *IdentityRepo) FindDelegation(ctx context.Context, tenantID, delegatorUserID, delegateServiceAccountID string) (auth.Delegation, error) {
	d, err := scanDelegation(r.db.QueryRowContext(ctx,
		`SELECT `+delegationColumns+` FROM delegations
		 WHERE tenant_id = $1::uuid
		   AND delegator_user_id = $2
		   AND delegate_service_account_id = $3
		   AND revoked_at IS NULL
		 ORDER BY created_at DESC
		 LIMIT 1`,
		tenantID, delegatorUserID, delegateServiceAccountID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.Delegation{}, auth.ErrNotFound
		}
		return auth.Delegation{}, fmt.Errorf("find delegation: %w", err)
	}
	return d, nil
}

// --- OIDC providers --------------------------------------------------------

const oidcProviderColumns = `id, name, issuer, client_id, client_secret_ref,
	redirect_path, enabled, env_managed, jit_role, admin_subjects, created_at`

func scanOIDCProvider(row rowScanner) (auth.OIDCProvider, error) {
	var p auth.OIDCProvider
	var adminSubjects json.RawMessage
	err := row.Scan(&p.ID, &p.Name, &p.Issuer, &p.ClientID, &p.ClientSecretRef,
		&p.RedirectPath, &p.Enabled, &p.EnvManaged, &p.JITRole, &adminSubjects, &p.CreatedAt)
	if err != nil {
		return auth.OIDCProvider{}, err
	}
	p.AdminSubjects = scopeSlice(adminSubjects)
	return p, nil
}

func (r *IdentityRepo) GetOIDCProvider(ctx context.Context, tenantID, id string) (auth.OIDCProvider, error) {
	p, err := scanOIDCProvider(r.db.QueryRowContext(ctx,
		`SELECT `+oidcProviderColumns+` FROM oidc_providers
		 WHERE tenant_id = $1::uuid AND id = $2`,
		tenantID, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.OIDCProvider{}, auth.ErrNotFound
		}
		return auth.OIDCProvider{}, fmt.Errorf("get oidc provider: %w", err)
	}
	return p, nil
}

func (r *IdentityRepo) ListOIDCProviders(ctx context.Context, tenantID string) ([]auth.OIDCProvider, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+oidcProviderColumns+` FROM oidc_providers
		 WHERE tenant_id = $1::uuid
		 ORDER BY created_at, id`,
		tenantID)
	if err != nil {
		return nil, fmt.Errorf("list oidc providers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []auth.OIDCProvider
	for rows.Next() {
		p, err := scanOIDCProvider(rows)
		if err != nil {
			return nil, fmt.Errorf("list oidc providers: scan: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list oidc providers: %w", err)
	}
	return out, nil
}

func (r *IdentityRepo) CreateOIDCProvider(ctx context.Context, tenantID string, p auth.OIDCProvider) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO oidc_providers
		 (tenant_id, id, name, issuer, client_id, client_secret_ref,
		  redirect_path, enabled)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8)`,
		tenantID, p.ID, p.Name, p.Issuer, p.ClientID, p.ClientSecretRef,
		p.RedirectPath, p.Enabled)
	if err != nil {
		return fmt.Errorf("create oidc provider: %w", err)
	}
	return nil
}

// UpsertEnvOIDCProvider writes the tenant's environment-owned row under its
// fixed id. Startup calls it on every boot, so it replaces whatever an
// earlier boot stored and re-enables a row DisableEnvOIDCProvider turned off.
func (r *IdentityRepo) UpsertEnvOIDCProvider(ctx context.Context, tenantID string, p auth.OIDCProvider) error {
	adminSubjects, err := scopesJSON(p.AdminSubjects)
	if err != nil {
		return fmt.Errorf("upsert env oidc provider: marshal admin subjects: %w", err)
	}
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO oidc_providers
		 (tenant_id, id, name, issuer, client_id, client_secret_ref,
		  redirect_path, enabled, env_managed, jit_role, admin_subjects)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, true, true, $8, $9::jsonb)
		 ON CONFLICT (tenant_id, id) DO UPDATE SET
		   name = EXCLUDED.name, issuer = EXCLUDED.issuer,
		   client_id = EXCLUDED.client_id,
		   client_secret_ref = EXCLUDED.client_secret_ref,
		   redirect_path = EXCLUDED.redirect_path,
		   enabled = true, env_managed = true,
		   jit_role = EXCLUDED.jit_role,
		   admin_subjects = EXCLUDED.admin_subjects`,
		tenantID, auth.EnvOIDCProviderID, p.Name, p.Issuer, p.ClientID,
		p.ClientSecretRef, p.RedirectPath, p.JITRole, adminSubjects)
	if err != nil {
		return fmt.Errorf("upsert env oidc provider: %w", err)
	}
	return nil
}

// DisableEnvOIDCProvider turns the tenant's environment-owned row off; a
// tenant that never had one is left untouched.
func (r *IdentityRepo) DisableEnvOIDCProvider(ctx context.Context, tenantID string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE oidc_providers SET enabled = false
		 WHERE tenant_id = $1::uuid AND env_managed`,
		tenantID)
	if err != nil {
		return fmt.Errorf("disable env oidc provider: %w", err)
	}
	return nil
}

// --- tenants ---------------------------------------------------------------

func (r *IdentityRepo) GetTenantBySlug(ctx context.Context, slug string) (string, error) {
	var id string
	err := r.db.QueryRowContext(ctx,
		`SELECT id FROM tenants WHERE slug = $1`, slug).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", auth.ErrNotFound
		}
		return "", fmt.Errorf("get tenant by slug: %w", err)
	}
	return id, nil
}

// --- OIDC states -----------------------------------------------------------

const oidcStateColumns = `id, state_hash, provider_id, COALESCE(user_id::text,''),
	nonce, pkce_verifier, return_to, subject, email,
	COALESCE(pending_link_user_id,''), expires_at, consumed_at, created_at`

func scanOIDCState(row rowScanner, tenantID string) (auth.OIDCState, error) {
	var s auth.OIDCState
	s.TenantID = tenantID
	err := row.Scan(&s.ID, &s.StateHash, &s.ProviderID, &s.UserID,
		&s.Nonce, &s.PKCEVerifier, &s.ReturnTo, &s.Subject, &s.Email,
		&s.PendingLinkUserID, &s.ExpiresAt, &s.ConsumedAt, &s.CreatedAt)
	if err != nil {
		return auth.OIDCState{}, err
	}
	return s, nil
}

func (r *IdentityRepo) CreateOIDCState(ctx context.Context, tenantID string, s auth.OIDCState) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO oidc_states
		 (tenant_id, id, state_hash, provider_id, user_id, nonce,
		  pkce_verifier, return_to, subject, email, pending_link_user_id,
		  expires_at, consumed_at)
		 VALUES ($1::uuid, $2, $3, $4, NULLIF($5,''), $6, $7, $8, $9, $10,
		         NULLIF($11,''), $12, $13)`,
		tenantID, s.ID, s.StateHash, s.ProviderID, s.UserID, s.Nonce,
		s.PKCEVerifier, s.ReturnTo, s.Subject, s.Email,
		s.PendingLinkUserID, s.ExpiresAt, s.ConsumedAt)
	if err != nil {
		return fmt.Errorf("create oidc state: %w", err)
	}
	return nil
}

func (r *IdentityRepo) GetOIDCState(ctx context.Context, tenantID, stateHash string) (auth.OIDCState, error) {
	s, err := scanOIDCState(r.db.QueryRowContext(ctx,
		`SELECT `+oidcStateColumns+` FROM oidc_states
		 WHERE tenant_id = $1::uuid AND state_hash = $2`,
		tenantID, stateHash), tenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.OIDCState{}, auth.ErrNotFound
		}
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.OIDCState{}, auth.ErrNotFound
		}
		return auth.OIDCState{}, fmt.Errorf("get oidc state: %w", err)
	}
	return s, nil
}

// ConsumeOIDCState performs the single-use transition: only a row still
// unconsumed flips consumed_at and returns itself; a replay or unknown hash
// reports auth.ErrNotFound.
func (r *IdentityRepo) ConsumeOIDCState(ctx context.Context, tenantID, stateHash string) (auth.OIDCState, error) {
	s, err := scanOIDCState(r.db.QueryRowContext(ctx,
		`UPDATE oidc_states SET consumed_at = now()
		 WHERE tenant_id = $1::uuid AND state_hash = $2 AND consumed_at IS NULL
		 RETURNING `+oidcStateColumns,
		tenantID, stateHash), tenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.OIDCState{}, auth.ErrNotFound
		}
		if errors.Is(err, sql.ErrNoRows) || isInvalidUUID(err) {
			return auth.OIDCState{}, auth.ErrNotFound
		}
		return auth.OIDCState{}, fmt.Errorf("consume oidc state: %w", err)
	}
	return s, nil
}
