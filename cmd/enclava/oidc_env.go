package main

import (
	"context"
	"fmt"
	"net/url"

	"enclava-go/internal/auth"
	"enclava-go/internal/config"
)

// ensureEnvOIDCProvider makes the login tenant's sign-in provider row match
// the OIDC_* environment on every start. With the issuer, client id and
// client secret all set it writes the row (a changed value replaces the
// stored one); with any of them unset it creates nothing and turns off a
// row an earlier start wrote, so removing the configuration removes that
// way in. The stored secret is only the env:<NAME> reference.
func ensureEnvOIDCProvider(ctx context.Context, cfg config.Config, repo auth.IdentityRepository, tenantID string) error {
	if cfg.OIDCIssuerURL == "" || cfg.OIDCClientID == "" || cfg.OIDCClientSecretRef == "" {
		if err := repo.DisableEnvOIDCProvider(ctx, tenantID); err != nil {
			return fmt.Errorf("disable env sign-in provider: %w", err)
		}
		return nil
	}
	// The login page reads "Continue with <name>".
	name := cfg.OIDCIssuerURL
	if u, err := url.Parse(cfg.OIDCIssuerURL); err == nil && u.Host != "" {
		name = u.Host
	}
	if err := repo.UpsertEnvOIDCProvider(ctx, tenantID, auth.OIDCProvider{
		Name:            name,
		Issuer:          cfg.OIDCIssuerURL,
		ClientID:        cfg.OIDCClientID,
		ClientSecretRef: cfg.OIDCClientSecretRef,
		RedirectPath:    cfg.OIDCRedirectPath,
		JITRole:         cfg.OIDCJITRole,
		AdminSubjects:   cfg.OIDCAdminSubjects,
	}); err != nil {
		return fmt.Errorf("write env sign-in provider: %w", err)
	}
	return nil
}
