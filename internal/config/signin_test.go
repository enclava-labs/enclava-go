package config

import (
	"os"
	"slices"
	"testing"
)

// signInEnv gives the test exactly the listed sign-in variables: every other
// one is unset, not empty, because an empty OIDC_JIT_ROLE is itself a value.
func signInEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{
		"OIDC_ISSUER_URL", "OIDC_CLIENT_ID", "OIDC_CLIENT_SECRET", "OIDC_REDIRECT_PATH",
		"OIDC_ADMIN_SUBJECTS", "OIDC_JIT_ROLE", "LOCAL_PASSWORD_LOGIN",
	} {
		t.Setenv(key, "")
		if value, ok := env[key]; ok {
			t.Setenv(key, value)
		} else if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	}
}

func TestLoadSignInDefaults(t *testing.T) {
	signInEnv(t, nil)
	var cfg Config
	if err := loadSignIn(&cfg); err != nil {
		t.Fatalf("loadSignIn with nothing set: %v", err)
	}
	if cfg.OIDCIssuerURL != "" || cfg.OIDCClientID != "" || cfg.OIDCClientSecretRef != "" {
		t.Fatalf("no provider must be configured, got %+v", cfg)
	}
	if cfg.OIDCRedirectPath != "/auth/oidc/env/callback" || cfg.OIDCJITRole != "member" || !cfg.LocalPasswordLogin {
		t.Fatalf("defaults = path %q role %q password %v", cfg.OIDCRedirectPath, cfg.OIDCJITRole, cfg.LocalPasswordLogin)
	}
}

func TestLoadSignInConfigured(t *testing.T) {
	signInEnv(t, map[string]string{
		"OIDC_ISSUER_URL":      "https://id.example.com",
		"OIDC_CLIENT_ID":       "shifra",
		"OIDC_CLIENT_SECRET":   "s3cret",
		"OIDC_ADMIN_SUBJECTS":  " sub-owner , sub-cofounder ,",
		"OIDC_JIT_ROLE":        "",
		"LOCAL_PASSWORD_LOGIN": "false",
	})
	var cfg Config
	if err := loadSignIn(&cfg); err != nil {
		t.Fatalf("loadSignIn: %v", err)
	}
	if cfg.OIDCIssuerURL != "https://id.example.com" || cfg.OIDCClientID != "shifra" {
		t.Fatalf("provider = %q / %q", cfg.OIDCIssuerURL, cfg.OIDCClientID)
	}
	// The secret itself stays in the environment; the config carries its name.
	if cfg.OIDCClientSecretRef != "env:OIDC_CLIENT_SECRET" {
		t.Fatalf("client secret ref = %q", cfg.OIDCClientSecretRef)
	}
	if !slices.Equal(cfg.OIDCAdminSubjects, []string{"sub-owner", "sub-cofounder"}) {
		t.Fatalf("admin subjects = %q", cfg.OIDCAdminSubjects)
	}
	// Set to empty, the first-login role is "none": unknown subjects are refused.
	if cfg.OIDCJITRole != "" || cfg.LocalPasswordLogin {
		t.Fatalf("role %q password %v, want no role and password login off", cfg.OIDCJITRole, cfg.LocalPasswordLogin)
	}
}

func TestLoadSignInRejectsUnusableConfiguration(t *testing.T) {
	provider := map[string]string{
		"OIDC_ISSUER_URL":    "https://id.example.com",
		"OIDC_CLIENT_ID":     "shifra",
		"OIDC_CLIENT_SECRET": "s3cret",
	}
	with := func(extra map[string]string) map[string]string {
		env := map[string]string{}
		for k, v := range provider {
			env[k] = v
		}
		for k, v := range extra {
			env[k] = v
		}
		return env
	}
	for name, env := range map[string]map[string]string{
		"issuer without client":           {"OIDC_ISSUER_URL": "https://id.example.com"},
		"client and secret, no issuer":    {"OIDC_CLIENT_ID": "shifra", "OIDC_CLIENT_SECRET": "s3cret"},
		"issuer is not a URL":             with(map[string]string{"OIDC_ISSUER_URL": "id.example.com"}),
		"redirect path the mux won't map": with(map[string]string{"OIDC_REDIRECT_PATH": "/sso/callback"}),
		"password switch is not a bool":   with(map[string]string{"LOCAL_PASSWORD_LOGIN": "maybe"}),
		"no way to sign in at all":        {"LOCAL_PASSWORD_LOGIN": "false"},
	} {
		t.Run(name, func(t *testing.T) {
			signInEnv(t, env)
			var cfg Config
			if err := loadSignIn(&cfg); err == nil {
				t.Fatalf("loadSignIn accepted %v", env)
			}
		})
	}
}
