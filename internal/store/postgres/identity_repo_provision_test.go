package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"enclava-go/internal/auth"
	"enclava-go/internal/store/postgres"
	"enclava-go/internal/testdb"
)

// A first login writes the user, its role and the issuer+subject link
// together: when any of the three cannot be written, none is.
func TestCreateUserWithIdentityIsAtomic(t *testing.T) {
	db := testdb.New(t)
	repo := postgres.NewIdentityRepo(db)
	ctx := context.Background()
	tenant := testdb.SeedTenant(t, db, "provision-atomic")
	if err := repo.CreateRole(ctx, tenant, auth.Role{ID: "role_member", Name: "member"}); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	const issuer = "https://id.example.com"
	provision := func(userID, roleID, subject string) error {
		_, err := repo.CreateUserWithIdentity(ctx, tenant,
			auth.User{ID: userID, TenantID: tenant, DisplayName: userID, Status: "active"},
			[]string{roleID},
			auth.AuthIdentity{ID: "aid_" + userID, UserID: userID, Issuer: issuer, Subject: subject, LinkedAt: time.Now().UTC()})
		return err
	}

	if err := provision("user_first", "role_member", "sub-1"); err != nil {
		t.Fatalf("provision: %v", err)
	}
	identity, err := repo.GetAuthIdentity(ctx, tenant, issuer, "sub-1")
	if err != nil || identity.UserID != "user_first" {
		t.Fatalf("identity = (%+v, %v), want it bound to user_first", identity, err)
	}
	roles, err := repo.RolesForUser(ctx, tenant, "user_first")
	if err != nil || len(roles) != 1 || roles[0].Name != "member" {
		t.Fatalf("roles = (%+v, %v), want [member]", roles, err)
	}

	// The subject is already bound: the second user is rolled back with it.
	if err := provision("user_second", "role_member", "sub-1"); err == nil {
		t.Fatal("a taken issuer+subject must refuse the write")
	}
	if _, err := repo.GetUser(ctx, tenant, "user_second"); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("user of a refused link = %v, want ErrNotFound", err)
	}

	// An unknown role leaves neither the user nor the link behind.
	if err := provision("user_third", "role_missing", "sub-3"); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("unknown role = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetUser(ctx, tenant, "user_third"); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("user of a refused role = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetAuthIdentity(ctx, tenant, issuer, "sub-3"); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("identity of a refused role = %v, want ErrNotFound", err)
	}
}
