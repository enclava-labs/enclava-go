package main

import (
	"context"
	"slices"
	"testing"

	"enclava-go/internal/auth"
	"enclava-go/internal/config"
	"enclava-go/internal/store/postgres"
	"enclava-go/internal/testdb"
)

// Startup writes the sign-in provider from OIDC_* on every boot: repeating
// it changes nothing, a changed issuer or client id replaces the stored
// values in the same row, and unsetting the values creates no row and turns
// an earlier one off without touching providers written any other way.
func TestEnsureEnvOIDCProvider(t *testing.T) {
	db := testdb.New(t)
	repo := postgres.NewIdentityRepo(db)
	tenant := testdb.SeedTenant(t, db, "bootstrap")
	ctx := context.Background()
	ensure := func(cfg config.Config) {
		t.Helper()
		if err := ensureEnvOIDCProvider(ctx, cfg, repo, tenant); err != nil {
			t.Fatalf("ensureEnvOIDCProvider: %v", err)
		}
	}
	providers := func() []auth.OIDCProvider {
		t.Helper()
		out, err := repo.ListOIDCProviders(ctx, tenant)
		if err != nil {
			t.Fatalf("list providers: %v", err)
		}
		return out
	}

	ensure(config.Config{})
	if got := providers(); len(got) != 0 {
		t.Fatalf("unset OIDC_* must create no provider, got %+v", got)
	}
	// A half-set configuration is unset too.
	ensure(config.Config{OIDCIssuerURL: "https://id.example.com", OIDCClientID: "shifra"})
	if got := providers(); len(got) != 0 {
		t.Fatalf("OIDC_* without a client secret must create no provider, got %+v", got)
	}

	cfg := config.Config{ //nolint:gosec // OIDCClientSecretRef is an env var reference, not a credential literal
		OIDCIssuerURL:       "https://id.example.com",
		OIDCClientID:        "shifra",
		OIDCClientSecretRef: "env:OIDC_CLIENT_SECRET",
		OIDCRedirectPath:    "/auth/oidc/env/callback",
		OIDCAdminSubjects:   []string{"sub-owner", "sub-cofounder"},
		OIDCJITRole:         "member",
	}
	ensure(cfg)
	first := providers()
	ensure(cfg)
	got := providers()
	if len(got) != 1 {
		t.Fatalf("two boots with the same values must leave one provider, got %+v", got)
	}
	p := got[0]
	if p.ID != auth.EnvOIDCProviderID || p.Name != "id.example.com" || p.Issuer != cfg.OIDCIssuerURL ||
		p.ClientID != "shifra" || p.ClientSecretRef != "env:OIDC_CLIENT_SECRET" ||
		p.RedirectPath != "/auth/oidc/env/callback" || !p.Enabled || !p.EnvManaged ||
		p.JITRole != "member" || !slices.Equal(p.AdminSubjects, cfg.OIDCAdminSubjects) {
		t.Fatalf("stored provider = %+v", p)
	}
	if !p.CreatedAt.Equal(first[0].CreatedAt) {
		t.Fatalf("a repeated boot must keep the row, created_at %v -> %v", first[0].CreatedAt, p.CreatedAt)
	}

	cfg.OIDCIssuerURL, cfg.OIDCClientID = "https://login.example.com", "shifra-2"
	cfg.OIDCAdminSubjects, cfg.OIDCJITRole = nil, ""
	ensure(cfg)
	got = providers()
	if len(got) != 1 {
		t.Fatalf("changed values must update the one row, got %+v", got)
	}
	p = got[0]
	if p.ID != auth.EnvOIDCProviderID || p.Name != "login.example.com" || p.Issuer != "https://login.example.com" ||
		p.ClientID != "shifra-2" || p.JITRole != "" || len(p.AdminSubjects) != 0 || !p.EnvManaged {
		t.Fatalf("updated provider = %+v", p)
	}

	if err := repo.CreateOIDCProvider(ctx, tenant, auth.OIDCProvider{ //nolint:gosec // ClientSecretRef is an env var reference, not a credential literal
		ID: "prov_sql", Name: "Inserted", Issuer: "https://other.example.com", ClientID: "c",
		ClientSecretRef: "env:OTHER_SECRET", RedirectPath: "/auth/oidc/prov_sql/callback", Enabled: true,
	}); err != nil {
		t.Fatalf("seed inserted provider: %v", err)
	}
	ensure(config.Config{})
	env, err := repo.GetOIDCProvider(ctx, tenant, auth.EnvOIDCProviderID)
	if err != nil || env.Enabled {
		t.Fatalf("env provider after unsetting OIDC_* = (%+v, %v), want it disabled", env, err)
	}
	inserted, err := repo.GetOIDCProvider(ctx, tenant, "prov_sql")
	if err != nil || !inserted.Enabled || inserted.EnvManaged || inserted.JITRole != "" {
		t.Fatalf("inserted provider = (%+v, %v), want it untouched and link-only", inserted, err)
	}

	ensure(cfg)
	env, err = repo.GetOIDCProvider(ctx, tenant, auth.EnvOIDCProviderID)
	if err != nil || !env.Enabled {
		t.Fatalf("env provider after setting OIDC_* again = (%+v, %v), want it enabled", env, err)
	}
}
