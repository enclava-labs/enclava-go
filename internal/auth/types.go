package auth

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ScopePlatformAdmin is the scope granting platform administration.
const ScopePlatformAdmin = "platform.admin"

// User is a tenant-scoped local account. PasswordHash is the bcrypt hash
// stored on the row; plaintext passwords never appear on any record.
type User struct {
	ID            string
	TenantID      string
	Email         string
	DisplayName   string
	Status        string // "active" | "disabled"
	Team          string // free-form team label; empty = no team
	PasswordHash  string
	PasswordSetAt *time.Time
	LastLoginAt   *time.Time
	CreatedAt     time.Time
}

// ResourceGrants bundles the four stored AI-resource grant documents a role
// carries. Every field follows the Allowlist mode contract and denies by
// default: absent/malformed/empty means no access, never unrestricted.
type ResourceGrants struct {
	Models           Allowlist
	Endpoints        Allowlist
	Assistants       Allowlist
	ExtractTemplates Allowlist
}

// Role is a named scope bundle assigned to users. Grants holds the stored
// resource grant documents (deny by default); scopes never imply grants.
type Role struct {
	ID        string
	Name      string
	Scopes    []string
	Grants    ResourceGrants
	CreatedAt time.Time
	// UpdatedAt is the optimistic-concurrency version stamp read by role
	// writers; UpdateRoleAtomically refuses a write whose read version has
	// been overtaken.
	UpdatedAt time.Time
}

// ServiceAccount is a tenant-scoped non-human actor with its own scope set.
type ServiceAccount struct {
	ID        string
	TenantID  string
	Name      string
	Scopes    []string
	Status    string // "active" | "disabled"
	CreatedAt time.Time
}

// Session is a server-revocable authenticated session record. TokenHash is
// sha256 of the opaque bearer token; CSRFToken is issued alongside it and
// required for cookie-authenticated mutations.
type Session struct {
	ID            string
	TenantID      string
	UserID        string
	TokenHash     string
	CSRFToken     string
	CreatedAt     time.Time
	ExpiresAt     time.Time
	IdleExpiresAt time.Time
	RevokedAt     *time.Time
	RevokeReason  string
}

// Delegation records that a delegator user authorized a delegate service
// account to exercise a subset of authority. AllowedScopes is the stored
// allowlist JSONB ({"mode":"list","items":[...]}).
type Delegation struct {
	ID                       string
	TenantID                 string
	DelegatorUserID          string
	DelegateServiceAccountID string
	AllowedScopes            json.RawMessage
	AllowedCollections       json.RawMessage
	ExpiresAt                time.Time
	RevokedAt                *time.Time
	CreatedAt                time.Time
}

// AuthIdentity links an external issuer+subject to a user.
type AuthIdentity struct {
	ID             string
	UserID         string
	Issuer         string
	Subject        string
	LinkedAt       time.Time
	LinkedByUserID string
}

// ErrNotFound is the auth-package sentinel for an absent identity row —
// callers distinguish "no such row" (deny) from a store failure.
var ErrNotFound = errors.New("auth: not found")

// EnvOIDCProviderID is the id of the provider row startup writes from the
// OIDC_* environment; it is also the {provider} segment of its login URLs.
const EnvOIDCProviderID = "env"

// OIDCProvider is a tenant-configured identity provider row. EnvManaged
// marks the one row the process environment owns: only it creates users on
// first login — JITRole names the role an unknown subject receives (empty
// refuses it) and AdminSubjects are the subjects that hold the admin role.
// Every other row binds identities through the explicit link step.
type OIDCProvider struct {
	ID              string
	Name            string
	Issuer          string
	ClientID        string
	ClientSecretRef string
	RedirectPath    string
	Enabled         bool
	EnvManaged      bool
	JITRole         string
	AdminSubjects   []string
	CreatedAt       time.Time
}

// OIDCState is a stored oidc_states row — the single-use artifact bridging
// an authorization request to its callback. StateHash is sha256 of the
// plaintext state value carried in the authorize URL. PendingLinkUserID,
// Email and Subject turn a consumed flow into a one-shot interactive link
// challenge (migration 007); they are empty on a plain begin-flow row.
type OIDCState struct {
	ID                string
	TenantID          string
	StateHash         string
	ProviderID        string
	UserID            string
	Nonce             string
	PKCEVerifier      string
	ReturnTo          string
	Subject           string
	Email             string
	PendingLinkUserID string
	ExpiresAt         time.Time
	ConsumedAt        *time.Time
	CreatedAt         time.Time
}

// IdentityRepository owns every identity row consumed by authentication
// (migration 002): tenants, users, roles, service accounts, API keys,
// sessions, auth identities, delegations and OIDC providers.
//
// Every method is tenant-scoped EXCEPT the two pre-authentication locators,
// which are the narrowly scoped global exception — a credential lookup must
// find the row before its tenant is known: FindKeyCandidates (bounded
// key-prefix candidate scan) and GetSessionByTokenHash (unique token-hash
// lookup). The service verifies the secret/hash, expiry and revocation
// BEFORE trusting the row's tenant_id; everything after is tenant-scoped.
type IdentityRepository interface {
	// Tenants (bootstrap/admin writes + the login-path slug locator).
	CreateTenant(ctx context.Context, slug, displayName string) (tenantID string, err error)
	// GetTenantBySlug resolves the login-path tenant locator: the browser
	// asserts only a slug, and the stored row supplies the UUID.
	GetTenantBySlug(ctx context.Context, slug string) (tenantID string, err error)
	// Roles.
	CreateRole(ctx context.Context, tenantID string, r Role) error
	AssignRole(ctx context.Context, tenantID, userID, roleID string) error
	RolesForUser(ctx context.Context, tenantID, userID string) ([]Role, error)
	// GetRoleByName resolves a role by its tenant-unique name; ErrNotFound
	// when the tenant has no such role.
	GetRoleByName(ctx context.Context, tenantID, name string) (Role, error)

	// Users.
	CreateUser(ctx context.Context, tenantID string, u User) error
	// CreateUserWithRoles inserts the user and its initial memberships in one
	// transaction: an unknown role id returns ErrNotFound and no user row is
	// left behind (ADM-I01). Returned user carries the stored created_at.
	CreateUserWithRoles(ctx context.Context, tenantID string, u User, roleIDs []string) (User, error)
	// CreateUserWithIdentity is CreateUserWithRoles plus the issuer+subject
	// link in the same transaction: a first login leaves either a user that
	// can sign in again or nothing at all.
	CreateUserWithIdentity(ctx context.Context, tenantID string, u User, roleIDs []string, a AuthIdentity) (User, error)
	GetUser(ctx context.Context, tenantID, userID string) (User, error)
	GetUserByEmail(ctx context.Context, tenantID, email string) (User, error)
	UpdateUserStatus(ctx context.Context, tenantID, userID, status string) error
	SetPassword(ctx context.Context, tenantID, userID, hash string, at time.Time) error
	TouchLastLogin(ctx context.Context, tenantID, userID string, at time.Time) error

	// Service accounts.
	CreateServiceAccount(ctx context.Context, tenantID string, sa ServiceAccount) error
	GetServiceAccount(ctx context.Context, tenantID, id string) (ServiceAccount, error)
	UpdateServiceAccountStatus(ctx context.Context, tenantID, id, status string) error

	// API keys.
	CreateAPIKey(ctx context.Context, tenantID string, k APIKeyRecord) error
	GetAPIKey(ctx context.Context, tenantID, id string) (APIKeyRecord, error)
	ListAPIKeys(ctx context.Context, tenantID string) ([]APIKeyRecord, error)
	UpdateAPIKey(ctx context.Context, tenantID string, k APIKeyRecord) error
	RevokeAPIKey(ctx context.Context, tenantID, id string, at time.Time) error
	TouchAPIKeyUsage(ctx context.Context, tenantID, id string, at time.Time) error
	// FindKeyCandidates is the pre-authentication locator: rows whose stored
	// digest equals one of the presented key's digests. Verify the secret,
	// expiry and revocation before trusting the row's tenant.
	FindKeyCandidates(ctx context.Context, prefix string, digests []string) ([]APIKeyRecord, error)

	// Sessions.
	CreateSession(ctx context.Context, tenantID string, s Session) error
	GetSession(ctx context.Context, tenantID, id string) (Session, error)
	// GetSessionByTokenHash is the pre-authentication locator: verify expiry,
	// idle and revocation before trusting the row's tenant.
	GetSessionByTokenHash(ctx context.Context, tokenHash string) (Session, error)
	TouchSession(ctx context.Context, tenantID, id string, idleUntil time.Time) error
	RevokeSession(ctx context.Context, tenantID, id string, at time.Time, reason string) error
	RevokeUserSessions(ctx context.Context, tenantID, userID string, at time.Time, reason string) error

	// External identities.
	RecordAuthIdentity(ctx context.Context, tenantID string, a AuthIdentity) error
	GetAuthIdentity(ctx context.Context, tenantID, issuer, subject string) (AuthIdentity, error)

	// Delegations.
	CreateDelegation(ctx context.Context, tenantID string, d Delegation) error
	GetDelegation(ctx context.Context, tenantID, id string) (Delegation, error)
	FindDelegation(ctx context.Context, tenantID, delegatorUserID, delegateServiceAccountID string) (Delegation, error)

	// OIDC providers (read side + admin write).
	CreateOIDCProvider(ctx context.Context, tenantID string, p OIDCProvider) error
	GetOIDCProvider(ctx context.Context, tenantID, id string) (OIDCProvider, error)
	ListOIDCProviders(ctx context.Context, tenantID string) ([]OIDCProvider, error)
	// UpsertEnvOIDCProvider writes the tenant's environment-owned provider
	// row (id EnvOIDCProviderID), replacing every field of an earlier one.
	UpsertEnvOIDCProvider(ctx context.Context, tenantID string, p OIDCProvider) error
	// DisableEnvOIDCProvider turns the tenant's environment-owned row off —
	// the state after the OIDC_* values are removed. No row is a no-op.
	DisableEnvOIDCProvider(ctx context.Context, tenantID string) error
	// table; ConsumeOIDCState is the atomic single-use transition
	// (UPDATE ... WHERE consumed_at IS NULL): a second consume reports
	// ErrNotFound, which callers treat as invalid/replayed state.
	CreateOIDCState(ctx context.Context, tenantID string, s OIDCState) error
	GetOIDCState(ctx context.Context, tenantID, stateHash string) (OIDCState, error)
	ConsumeOIDCState(ctx context.Context, tenantID, stateHash string) (OIDCState, error)
}
