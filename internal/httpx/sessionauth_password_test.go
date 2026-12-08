package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"enclava-go/internal/auth"
)

// TestLocalPasswordLoginDisabled pins LOCAL_PASSWORD_LOGIN=false: a correct
// password issues no session, neither on the sign-in form nor through the
// OIDC link confirmation; the page shows no password form and keeps the
// provider link as the way in.
func TestLocalPasswordLoginDisabled(t *testing.T) {
	app, repo, tenant := newSessionApp(t)
	seedLoginUser(t, repo, tenant, "login@example.com", "correct-horse")
	app.sessionAuth.oidc = auth.NewOIDCService(repo, nil)
	if err := repo.UpsertEnvOIDCProvider(context.Background(), tenant, auth.OIDCProvider{ //nolint:gosec // ClientSecretRef is an env var reference, not a credential literal
		Name: "id.example.com", Issuer: "https://id.example.com", ClientID: "shifra",
		ClientSecretRef: "env:OIDC_CLIENT_SECRET", RedirectPath: "/auth/oidc/env/callback",
	}); err != nil {
		t.Fatalf("seed env provider: %v", err)
	}
	app.sessionAuth.SetLocalPasswordLogin(false)

	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}
	credentials := url.Values{"email": {"login@example.com"}, "password": {"correct-horse"}}
	for _, path := range []string{"/dashboard/login", "/auth/oidc/link"} {
		form := url.Values{"link_token": {"any"}}
		for k, v := range credentials {
			form[k] = v
		}
		rec := post(path, form)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s with a correct password expected 403, got %d body=%s", path, rec.Code, rec.Body.String())
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == sessionCookieName {
				t.Fatalf("POST %s must not issue a session", path)
			}
		}
		// The refusal still shows the way in.
		if body := rec.Body.String(); !strings.Contains(body, `href="/auth/oidc/env/start"`) || strings.Contains(body, `name="password"`) {
			t.Fatalf("POST %s refusal must offer the provider and no password field; got %s", path, body)
		}
	}

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard/login", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `href="/auth/oidc/env/start"`) {
		t.Fatalf("login page expected 200 with the provider link, got %d body=%s", rec.Code, body)
	}
	for _, absent := range []string{`name="password"`, `action="/dashboard/login"`} {
		if strings.Contains(body, absent) {
			t.Fatalf("login page must not render %s when password login is off; got %s", absent, body)
		}
	}

	// Switched back on, the same credentials sign in.
	app.sessionAuth.SetLocalPasswordLogin(true)
	postLogin(t, app, "login@example.com", "correct-horse", "")
}
