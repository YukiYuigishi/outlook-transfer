package auth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func testToken(expiry time.Time) *oauth2.Token {
	return &oauth2.Token{AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", TokenType: "Bearer", Expiry: expiry}
}

func TestTokenStoragePermissionsAndConfigurationBinding(t *testing.T) {
	cfg := testConfig(t)
	if _, err := Open(cfg); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("missing token did not require a login: %v", err)
	}
	token := testToken(time.Now().Add(time.Hour))
	if err := saveToken(cfg, token); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{filepath.Dir(cfg.TokenFile): 0700, cfg.TokenFile: 0600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("private storage permissions differ from %o", mode)
		}
	}
	p, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if access, err := p.AccessToken(t.Context()); err != nil || access != token.AccessToken {
		t.Fatalf("could not reuse stored token: %v", err)
	}
	for _, c := range []Config{
		{ClientID: cfg.ClientID, Email: "other@example.invalid", Tenant: cfg.Tenant, TokenFile: cfg.TokenFile, RedirectURI: cfg.RedirectURI},
		{ClientID: "00000000-0000-4000-8000-000000000002", Email: cfg.Email, Tenant: cfg.Tenant, TokenFile: cfg.TokenFile, RedirectURI: cfg.RedirectURI},
		{ClientID: cfg.ClientID, Email: cfg.Email, Tenant: "organizations", TokenFile: cfg.TokenFile, RedirectURI: cfg.RedirectURI},
	} {
		if _, err := Open(c); err == nil {
			t.Fatal("token used with a different account or client")
		}
	}
	if err := os.Chmod(cfg.TokenFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(cfg); err == nil {
		t.Fatal("insecure token file permissions accepted")
	}
	if err := os.Chmod(cfg.TokenFile, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(cfg.TokenFile), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(cfg); err == nil {
		t.Fatal("insecure token directory permissions accepted")
	}
	if err := os.Chmod(filepath.Dir(cfg.TokenFile), 0700); err != nil {
		t.Fatal(err)
	}
	target := cfg.TokenFile
	cfg.TokenFile = filepath.Join(filepath.Dir(target), "linked-token.json")
	if err := os.Symlink(target, cfg.TokenFile); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(cfg); err == nil {
		t.Fatal("token symlink accepted for reading")
	}
	if err := saveToken(cfg, token); err == nil {
		t.Fatal("token symlink accepted for writing")
	}
}

func TestConcurrentRefreshIsSerializedAndPersisted(t *testing.T) {
	cfg := testConfig(t)
	if err := saveToken(cfg, testToken(time.Now().Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	p, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	p.client = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil || r.Method != http.MethodPost || r.Form.Get("grant_type") != "refresh_token" ||
			r.Form.Get("refresh_token") != "synthetic-refresh" || r.Form.Get("client_id") != cfg.ClientID || r.Form.Get("client_secret") != "" {
			t.Error("incorrect synthetic refresh request")
		}
		return jsonResponse(http.StatusOK, `{"access_token":"rotated-access","refresh_token":"rotated-refresh","token_type":"Bearer","expires_in":3600}`), nil
	})}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			access, err := p.AccessToken(t.Context())
			if err != nil || access != "rotated-access" {
				t.Errorf("synthetic refresh failed: %v", err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("refresh called %d times, want 1", calls.Load())
	}
	restored, err := loadToken(cfg)
	if err != nil || restored.RefreshToken != "rotated-refresh" || restored.AccessToken != "rotated-access" {
		t.Fatalf("rotated credentials were not saved: %v", err)
	}
}

func TestRefreshFailureDoesNotPersistOrLeak(t *testing.T) {
	cfg := testConfig(t)
	if err := saveToken(cfg, testToken(time.Now().Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	p, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.client = &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"synthetic-private-description"}`), nil
	})}
	access, err := p.AccessToken(t.Context())
	if !errors.Is(err, ErrLoginRequired) || access != "" || strings.Contains(err.Error(), "synthetic-private-description") {
		t.Fatal("failed refresh did not produce a redacted login-required result")
	}
	restored, err := loadToken(cfg)
	if err != nil || restored.RefreshToken != "synthetic-refresh" {
		t.Fatalf("failed refresh changed the stored credentials: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.AccessToken(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled token request was not canceled")
	}
}

func TestRotatedTokenIsRetainedAfterPersistenceError(t *testing.T) {
	cfg := testConfig(t)
	if err := saveToken(cfg, testToken(time.Now().Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	p, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	p.client = &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return jsonResponse(http.StatusOK, `{"access_token":"rotated-access","refresh_token":"rotated-refresh","token_type":"Bearer","expires_in":3600}`), nil
	})}
	if err := os.Chmod(cfg.TokenFile, 0644); err != nil {
		t.Fatal(err)
	}
	if access, err := p.AccessToken(t.Context()); err == nil || access != "" {
		t.Fatal("unpersisted refresh was returned as usable")
	}
	if err := os.Chmod(cfg.TokenFile, 0600); err != nil {
		t.Fatal(err)
	}
	if access, err := p.AccessToken(t.Context()); err != nil || access != "rotated-access" {
		t.Fatalf("rotated token was lost after persistence error: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatal("persistence error caused an unnecessary second token rotation")
	}
	if restored, err := loadToken(cfg); err != nil || restored.RefreshToken != "rotated-refresh" {
		t.Fatalf("rotated token was not saved on retry: %v", err)
	}
}
