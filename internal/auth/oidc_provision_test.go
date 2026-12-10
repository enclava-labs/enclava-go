package auth_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"enclava-go/internal/auth"
	"enclava-go/internal/store/postgres"
	"enclava-go/internal/testdb"
)

// seedEnvProvider writes the environment-owned provider row for issuer and
// the admin and member roles `enclava bootstrap` seeds into every tenant.
func seedEnvProvider(t *testing.T, repo *postgres.IdentityRepo, tenantID, issuer, jitRole string, adminSubjects ...string) {
	t.Helper()
	ctx := context.Background()
	for _, role := range []auth.Role{
		{ID: "role_admin", Name: auth.AdminRoleName, Scopes: []string{auth.ScopePlatformAdmin}},
		{ID: "role_member", Name: "member", Scopes: []string{"models.list"}},
	} {
		if err := repo.CreateRole(ctx, tenantID, role); err != nil {
			t.Fatalf("seed role %s: %v", role.Name, err)
		}
	}
	setEnvProvider(t, repo, tenantID, issuer, jitRole, adminSubjects...)
}

// setEnvProvider is what a restart with new OIDC_* values does to the row.
func setEnvProvider(t *testing.T, repo *postgres.IdentityRepo, tenantID, issuer, jitRole string, adminSubjects ...string) {
	t.Helper()
	err := repo.UpsertEnvOIDCProvider(context.Background(), tenantID, auth.OIDCProvider{ //nolint:gosec // ClientSecretRef below is an env var reference, not a credential literal
		Name:            "Platform",
		Issuer:          issuer,
		ClientID:        "client-stub",
		ClientSecretRef: "env:ENCLAVA_TEST_STUB_SECRET",
		RedirectPath:    "/auth/oidc/env/callback",
		JITRole:         jitRole,
		AdminSubjects:   adminSubjects,
	})
	if err != nil {
		t.Fatalf("write env provider: %v", err)
	}
}

// envOIDCFixture is a tenant whose only sign-in provider is the
// environment-owned row, pointed at a stub issuer.
func envOIDCFixture(t *testing.T, jitRole string, adminSubjects ...string) (*postgres.IdentityRepo, *auth.OIDCService, string, *stubOIDCProvider) {
	t.Helper()
	db := testdb.New(t)
	repo := postgres.NewIdentityRepo(db)
	t.Setenv("ENCLAVA_TEST_STUB_SECRET", "stub-secret")
	stub := newStubOIDCProvider(t, db)
	tenant := testdb.SeedTenant(t, db, "tenant-"+randName())
	seedEnvProvider(t, repo, tenant, stub.srv.URL, jitRole, adminSubjects...)
	return repo, auth.NewOIDCService(repo, auth.EnvSecretResolver), tenant, stub
}

// setStubClaims sets the profile claims the stub issuer signs into the next
// ID tokens and restores the shared defaults when the test ends.
func setStubClaims(t *testing.T, email string, emailVerified bool, name string) {
	t.Helper()
	prevEmail, prevVerified, prevName := stubEmail, stubEmailVerified, stubName
	t.Cleanup(func() { stubEmail, stubEmailVerified, stubName = prevEmail, prevVerified, prevName })
	stubEmail, stubEmailVerified, stubName = email, emailVerified, name
}

// envSignIn runs one authorization-code round trip through the
// environment-owned provider as subject.
func envSignIn(t *testing.T, svc *auth.OIDCService, tenantID, subject string) (auth.FlowResult, error) {
	t.Helper()
	ctx := context.Background()
	flow, err := svc.BeginFlow(ctx, tenantID, auth.EnvOIDCProviderID, "/dashboard", "https://app.example.com")
	if err != nil {
		t.Fatalf("BeginFlow: %v", err)
	}
	return svc.CompleteFlow(ctx, tenantID, flow.State, subject, "https://app.example.com")
}

func roleNames(t *testing.T, repo *postgres.IdentityRepo, tenantID, userID string) []string {
	t.Helper()
	roles, err := repo.RolesForUser(context.Background(), tenantID, userID)
	if err != nil {
		t.Fatalf("roles for %s: %v", userID, err)
	}
	names := make([]string, 0, len(roles))
	for _, role := range roles {
		names = append(names, role.Name)
	}
	slices.Sort(names)
	return names
}

// A subject the configured issuer presents for the first time gets an
// account with no SQL and no password: admin when OIDC_ADMIN_SUBJECTS lists
// it, the first-login role otherwise.
func TestEnvProviderFirstLoginCreatesAdminAndMember(t *testing.T) {
	repo, svc, tenant, stub := envOIDCFixture(t, "member", "sub-owner")
	ctx := context.Background()

	setStubClaims(t, "owner@example.com", true, "Olivia Owner")
	res, err := envSignIn(t, svc, tenant, "sub-owner")
	if err != nil {
		t.Fatalf("first login of a listed subject: %v", err)
	}
	if res.UserID == "" || res.LinkRequired || res.ReturnTo != "/dashboard" {
		t.Fatalf("first login must resolve a user with no link step, got %+v", res)
	}
	owner, err := repo.GetUser(ctx, tenant, res.UserID)
	if err != nil {
		t.Fatalf("created user: %v", err)
	}
	if owner.Email != "owner@example.com" || owner.DisplayName != "Olivia Owner" || owner.Status != "active" {
		t.Fatalf("created user attributes = %+v", owner)
	}
	if owner.PasswordHash != "" || owner.PasswordSetAt != nil {
		t.Fatalf("a first-login user must have no password, got %+v", owner)
	}
	if got := roleNames(t, repo, tenant, owner.ID); !slices.Equal(got, []string{"admin"}) {
		t.Fatalf("listed subject roles = %v, want [admin]", got)
	}
	identity, err := repo.GetAuthIdentity(ctx, tenant, stub.srv.URL, "sub-owner")
	if err != nil || identity.UserID != owner.ID || identity.LinkedByUserID != "" {
		t.Fatalf("identity link = (%+v, %v), want subject bound to the new user with no linker", identity, err)
	}
	again, err := envSignIn(t, svc, tenant, "sub-owner")
	if err != nil || again.UserID != owner.ID {
		t.Fatalf("second login = (%+v, %v), want the same user %s", again, err, owner.ID)
	}

	// An unverified email is not stored, and the subject names the user when
	// the issuer sends no name.
	setStubClaims(t, "member@example.com", false, "")
	res, err = envSignIn(t, svc, tenant, "sub-member")
	if err != nil {
		t.Fatalf("first login of an unlisted subject: %v", err)
	}
	member, err := repo.GetUser(ctx, tenant, res.UserID)
	if err != nil {
		t.Fatalf("created member: %v", err)
	}
	if member.Email != "" || member.DisplayName != "sub-member" {
		t.Fatalf("member attributes = %+v, want no email and the subject as name", member)
	}
	if got := roleNames(t, repo, tenant, member.ID); !slices.Equal(got, []string{"member"}) {
		t.Fatalf("unlisted subject roles = %v, want [member]", got)
	}
	// Users without an email do not collide with each other.
	if _, err := envSignIn(t, svc, tenant, "sub-member-2"); err != nil {
		t.Fatalf("second email-less first login: %v", err)
	}
}

func TestEnvProviderRefusesUnknownSubjectWithoutJITRole(t *testing.T) {
	repo, svc, tenant, stub := envOIDCFixture(t, "", "sub-owner")
	ctx := context.Background()
	setStubClaims(t, "", false, "")

	res, err := envSignIn(t, svc, tenant, "sub-stranger")
	if err == nil {
		t.Fatalf("an unlisted subject must be refused when OIDC_JIT_ROLE is empty, got %+v", res)
	}
	users, err := repo.ListUsers(ctx, tenant)
	if err != nil || len(users) != 0 {
		t.Fatalf("a refused subject must leave no user, got (%+v, %v)", users, err)
	}
	if _, err := repo.GetAuthIdentity(ctx, tenant, stub.srv.URL, "sub-stranger"); err == nil {
		t.Fatal("a refused subject must leave no identity")
	}
	// The listed admin is still admitted.
	res, err = envSignIn(t, svc, tenant, "sub-owner")
	if err != nil || res.UserID == "" {
		t.Fatalf("listed subject = (%+v, %v), want a created admin", res, err)
	}
	if got := roleNames(t, repo, tenant, res.UserID); !slices.Equal(got, []string{"admin"}) {
		t.Fatalf("listed subject roles = %v, want [admin]", got)
	}
}

// Decision D-06: identity is issuer+subject. A verified email equal to a
// local user's neither signs in as that user nor binds to it; the subject
// gets its own account and the address stays with the local one.
func TestEnvProviderSameEmailDoesNotMerge(t *testing.T) {
	repo, svc, tenant, stub := envOIDCFixture(t, "member")
	ctx := context.Background()
	local := seedPasswordUser(t, repo, tenant, "shared@example.com", "correct-horse")
	if err := repo.AssignRole(ctx, tenant, local.ID, "role_admin"); err != nil {
		t.Fatalf("make local user admin: %v", err)
	}

	setStubClaims(t, "shared@example.com", true, "Same Address")
	res, err := envSignIn(t, svc, tenant, "sub-same-email")
	if err != nil {
		t.Fatalf("first login with a taken email: %v", err)
	}
	if res.LinkRequired || res.UserID == "" || res.UserID == local.ID {
		t.Fatalf("a matching email must not select the local account, got %+v (local %s)", res, local.ID)
	}
	created, err := repo.GetUser(ctx, tenant, res.UserID)
	if err != nil {
		t.Fatalf("created user: %v", err)
	}
	if created.Email != "" || created.DisplayName != "Same Address" {
		t.Fatalf("created user attributes = %+v, want no email and the claimed name", created)
	}
	if got := roleNames(t, repo, tenant, created.ID); !slices.Equal(got, []string{"member"}) {
		t.Fatalf("created user roles = %v, want [member] — never the local admin's", got)
	}
	links, err := repo.ListAuthIdentitiesForUser(ctx, tenant, local.ID)
	if err != nil || len(links) != 0 {
		t.Fatalf("the local account must gain no identity, got (%+v, %v)", links, err)
	}
	holder, err := repo.GetUserByEmail(ctx, tenant, "shared@example.com")
	if err != nil || holder.ID != local.ID {
		t.Fatalf("email holder = (%+v, %v), want the local account %s", holder, err, local.ID)
	}
	identity, err := repo.GetAuthIdentity(ctx, tenant, stub.srv.URL, "sub-same-email")
	if err != nil || identity.UserID != created.ID {
		t.Fatalf("identity = (%+v, %v), want it bound to the new user", identity, err)
	}
}

// Only the environment-owned row creates users. A provider row written any
// other way keeps the explicit link step, even next to an env provider.
func TestSecondIssuerStillNeedsExplicitLink(t *testing.T) {
	_, repo, svc, tenant, _ := oidcFixture(t)
	ctx := context.Background()
	seedEnvProvider(t, repo, tenant, "https://id.example.com", "member", "sub-other-issuer")

	flow, err := svc.BeginFlow(ctx, tenant, "prov_stub", "", "https://app.example.com")
	if err != nil {
		t.Fatalf("BeginFlow: %v", err)
	}
	if scope := oidcParams(t, flow.AuthURL).Get("scope"); strings.Contains(scope, "profile") {
		t.Fatalf("a linked provider must request the scopes it always did, got %q", scope)
	}
	res, err := svc.CompleteFlow(ctx, tenant, flow.State, "sub-other-issuer", "https://app.example.com")
	if err != nil {
		t.Fatalf("CompleteFlow: %v", err)
	}
	if !res.LinkRequired || res.UserID != "" || res.LinkToken == "" {
		t.Fatalf("a second issuer's unknown subject must get the link step, got %+v", res)
	}
	users, err := repo.ListUsers(ctx, tenant)
	if err != nil || len(users) != 0 {
		t.Fatalf("the link step must create no user, got (%+v, %v)", users, err)
	}
}

// A subject added to OIDC_ADMIN_SUBJECTS after its account exists is raised
// on its next login; taking it off the list again leaves the role in place.
func TestEnvProviderRaisesListedSubjectAndNeverDemotes(t *testing.T) {
	repo, svc, tenant, stub := envOIDCFixture(t, "member")
	setStubClaims(t, "", false, "")

	res, err := envSignIn(t, svc, tenant, "sub-late")
	if err != nil {
		t.Fatalf("first login: %v", err)
	}
	userID := res.UserID
	if got := roleNames(t, repo, tenant, userID); !slices.Equal(got, []string{"member"}) {
		t.Fatalf("roles before listing = %v, want [member]", got)
	}

	setEnvProvider(t, repo, tenant, stub.srv.URL, "member", "sub-late")
	res, err = envSignIn(t, svc, tenant, "sub-late")
	if err != nil || res.UserID != userID {
		t.Fatalf("login after listing = (%+v, %v), want the same user %s", res, err, userID)
	}
	if got := roleNames(t, repo, tenant, userID); !slices.Equal(got, []string{"admin", "member"}) {
		t.Fatalf("roles after listing = %v, want [admin member]", got)
	}

	setEnvProvider(t, repo, tenant, stub.srv.URL, "member")
	if _, err := envSignIn(t, svc, tenant, "sub-late"); err != nil {
		t.Fatalf("login after unlisting: %v", err)
	}
	if got := roleNames(t, repo, tenant, userID); !slices.Equal(got, []string{"admin", "member"}) {
		t.Fatalf("roles after unlisting = %v, want [admin member] — unlisting never demotes", got)
	}
}
