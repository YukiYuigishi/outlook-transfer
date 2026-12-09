package auth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := normalizeConfig(Config{
		ClientID:  "00000000-0000-4000-8000-000000000001",
		Email:     "account@example.invalid",
		TokenFile: filepath.Join(t.TempDir(), "private", "token.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestConfigAndAuthorizationURL(t *testing.T) {
	cfg := testConfig(t)
	oauth := oauthConfig(cfg)
	verifier := oauth2.GenerateVerifier()
	u, err := url.Parse(authorizationURL(cfg, oauth, "test-state", verifier))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "https" || u.Host != "login.microsoftonline.com" || u.Path != "/common/oauth2/v2.0/authorize" ||
		q.Get("client_id") != cfg.ClientID || q.Get("redirect_uri") != defaultRedirectURI ||
		q.Get("login_hint") != cfg.Email || q.Get("response_type") != "code" || q.Get("response_mode") != "query" ||
		q.Get("state") != "test-state" || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") != oauth2.S256ChallengeFromVerifier(verifier) || q.Get("code_verifier") != "" {
		t.Fatal("authorization URL does not have the required account and PKCE parameters")
	}
	if q.Get("scope") != "https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send offline_access" {
		t.Fatal("unexpected OAuth scopes")
	}
	if oauth.Endpoint.TokenURL != "https://login.microsoftonline.com/common/oauth2/v2.0/token" {
		t.Fatal("unexpected token endpoint")
	}
}

func TestConfigurationRejectsInvalidAuthorityAndRedirect(t *testing.T) {
	cfg := testConfig(t)
	for _, uri := range []string{
		"http://0.0.0.0:51234", "http://example.invalid:51234", "http://localhost:51234", "http://[::1]:51234",
		"https://127.0.0.1:51234", "http://127.0.0.1", "http://127.0.0.1:0", "http://127.0.0.1:65536",
		"http://127.0.0.1:51234?x=y", "http://127.0.0.1:51234#", "http://name@127.0.0.1:51234",
	} {
		t.Run(uri, func(t *testing.T) {
			c := cfg
			c.RedirectURI = uri
			if _, err := normalizeConfig(c); err == nil {
				t.Fatal("invalid redirect accepted")
			}
		})
	}
	for _, tenant := range []string{"..", "common?", "../common", "example.invalid/path", "#", "foo@bar"} {
		t.Run(tenant, func(t *testing.T) {
			c := cfg
			c.Tenant = tenant
			if _, err := normalizeConfig(c); err == nil {
				t.Fatal("invalid tenant accepted")
			}
		})
	}
}

func TestCallbackRequiresStateHostPathAndSingleCode(t *testing.T) {
	redirect, err := parseRedirect("http://127.0.0.1:51234/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	cb := newCallback(redirect, "expected-state")
	for _, tc := range []struct {
		method, uri string
		status      int
	}{
		{http.MethodGet, redirect.String() + "?state=wrong&code=synthetic", http.StatusBadRequest},
		{http.MethodGet, redirect.String() + "?state=expected-state&state=duplicate&code=synthetic", http.StatusBadRequest},
		{http.MethodGet, redirect.String() + "?state=expected-state&code=foo&code=bar", http.StatusBadRequest},
		{http.MethodGet, redirect.String() + "?state=expected-state&code=foo&error=foo", http.StatusBadRequest},
		{http.MethodGet, "http://127.0.0.1:51234/wrong?state=expected-state&code=synthetic", http.StatusNotFound},
		{http.MethodGet, "http://example.invalid:51234/oauth/callback?state=expected-state&code=synthetic", http.StatusNotFound},
		{http.MethodPost, redirect.String() + "?state=expected-state&code=synthetic", http.StatusMethodNotAllowed},
	} {
		w := httptest.NewRecorder()
		cb.ServeHTTP(w, httptest.NewRequest(tc.method, tc.uri, nil))
		if w.Code != tc.status {
			t.Errorf("malformed callback: got %d, want %d", w.Code, tc.status)
		}
		select {
		case <-cb.done:
			t.Fatal("malformed callback consumed the one-time result")
		default:
		}
	}
	validURI := redirect.String() + "?state=expected-state&code=synthetic-code&session_state=synthetic-session"
	w := httptest.NewRecorder()
	cb.ServeHTTP(w, httptest.NewRequest(http.MethodGet, validURI, nil))
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "synthetic-code") {
		t.Fatal("successful callback did not return a safe response")
	}
	select {
	case result := <-cb.done:
		if result.err != nil || result.code != "synthetic-code" {
			t.Fatal("incorrect callback result")
		}
	default:
		t.Fatal("missing callback result")
	}
	w = httptest.NewRecorder()
	cb.ServeHTTP(w, httptest.NewRequest(http.MethodGet, validURI, nil))
	if w.Code != http.StatusConflict {
		t.Fatal("callback was accepted twice")
	}
}

func TestDeniedCallbackIsRedacted(t *testing.T) {
	redirect, _ := parseRedirect(defaultRedirectURI)
	cb := newCallback(redirect, "expected-state")
	w := httptest.NewRecorder()
	uri := redirect.String() + "/?state=expected-state&error=access_denied&error_description=synthetic-private-description"
	cb.ServeHTTP(w, httptest.NewRequest(http.MethodGet, uri, nil))
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "synthetic-private-description") {
		t.Fatal("authorization error was not redacted")
	}
	select {
	case result := <-cb.done:
		if result.err == nil || strings.Contains(result.err.Error(), "synthetic-private-description") || result.code != "" {
			t.Fatal("provider denial was not redacted")
		}
	default:
		t.Fatal("provider denial did not complete the callback")
	}
}

// roundTripper is a synthetic token endpoint; tests need no network sockets.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, data string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(data)),
	}
}

func TestExchangeUsesPKCEAndPublicClient(t *testing.T) {
	cfg := testConfig(t)
	oauth := oauthConfig(cfg)
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Error("authorization request did not contain a form")
		}
		if r.Method != http.MethodPost || r.URL.String() != oauth.Endpoint.TokenURL ||
			r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "synthetic-code" ||
			r.Form.Get("code_verifier") != "synthetic-verifier" || r.Form.Get("redirect_uri") != cfg.RedirectURI ||
			r.Form.Get("client_id") != cfg.ClientID || r.Form.Get("client_secret") != "" || r.Header.Get("Authorization") != "" {
			t.Error("token exchange is not a PKCE public-client request")
		}
		return jsonResponse(http.StatusOK, `{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3600}`), nil
	})}
	token, err := exchangeCode(t.Context(), oauth, client, "synthetic-code", "synthetic-verifier")
	if err != nil || token.AccessToken != "synthetic-access" || token.RefreshToken != "synthetic-refresh" {
		t.Fatalf("synthetic code exchange failed: %v", err)
	}
	client.Transport = roundTripper(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"synthetic-private-description"}`), nil
	})
	if _, err := exchangeCode(t.Context(), oauth, client, "synthetic-code", "synthetic-verifier"); err == nil || strings.Contains(err.Error(), "synthetic-private-description") {
		t.Fatal("exchange error was not redacted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := exchangeCode(ctx, oauth, client, "synthetic-code", "synthetic-verifier"); err == nil {
		t.Fatal("canceled exchange succeeded")
	}
}
