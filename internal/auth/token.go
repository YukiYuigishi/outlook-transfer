package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/oauth2"
)

const (
	tokenFileVersion = 1
	maxTokenFileSize = 1 << 20
	refreshAhead     = time.Minute
)

// ErrLoginRequired is returned when interactive authorization is needed.
var ErrLoginRequired = errors.New("authorization required for Microsoft account; run transfer login")

type tokenDocument struct {
	Version     int           `json:"version"`
	ClientID    string        `json:"client_id"`
	Email       string        `json:"email"`
	Tenant      string        `json:"tenant"`
	RedirectURI string        `json:"redirect_uri"`
	Token       *oauth2.Token `json:"token"`
}

// Provider returns access tokens for the configured account. Refreshes and
// writes to the token file are serialized within one service process.
type Provider struct {
	cfg    Config
	oauth  *oauth2.Config
	client *http.Client
	mu     sync.Mutex
	token  *oauth2.Token
	dirty  bool
}

// Open reads a previously authorized token. It performs no network requests.
func Open(cfg Config) (*Provider, error) {
	cfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	token, err := loadToken(cfg)
	if err != nil {
		return nil, err
	}
	return &Provider{cfg: cfg, oauth: oauthConfig(cfg), client: tokenHTTPClient(), token: token}, nil
}

// AccessToken refreshes an expired or soon-to-expire token and persists any
// rotated refresh token before returning it to the caller. Provider response
// bodies and authorization credentials are never included in returned errors.
func (p *Provider) AccessToken(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Keep an already-rotated refresh token in memory if the prior disk write
	// failed. Try persisting it again before performing another refresh.
	if p.dirty {
		if err := p.persist(); err != nil {
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if time.Until(p.token.Expiry) > refreshAhead {
		return p.token.AccessToken, nil
	}

	requestCtx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()
	requestCtx = context.WithValue(requestCtx, oauth2.HTTPClient, p.client)
	// Force a refresh even if oauth2's smaller default expiry margin has not
	// yet elapsed. The old access token is not needed by the token endpoint.
	current := *p.token
	current.AccessToken = ""
	refreshed, err := p.oauth.TokenSource(requestCtx, &current).Token()
	if err != nil {
		if requestCtx.Err() != nil {
			return "", requestCtx.Err()
		}
		return "", sanitizedRefreshError(err)
	}
	if !validToken(refreshed) || !refreshed.Expiry.After(time.Now()) {
		return "", ErrLoginRequired
	}
	p.token = refreshed
	p.dirty = true
	if err := p.persist(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return p.token.AccessToken, nil
}

func (p *Provider) persist() error {
	if err := saveToken(p.cfg, p.token); err != nil {
		return err
	}
	p.dirty = false
	return nil
}

func sanitizedRefreshError(err error) error {
	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) {
		switch retrieveErr.ErrorCode {
		case "invalid_grant", "interaction_required", "consent_required", "login_required", "invalid_client", "unauthorized_client":
			return ErrLoginRequired
		}
	}
	return errors.New("could not refresh Microsoft authorization; retry or run transfer login")
}

func validToken(token *oauth2.Token) bool {
	return token != nil && !token.Expiry.IsZero() && token.Type() == "Bearer" &&
		validTokenString(token.AccessToken) && validTokenString(token.RefreshToken)
}

func validTokenString(s string) bool {
	return s != "" && len(s) < maxTokenFileSize && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) == -1
}

func privateTokenDirectory(tokenFile string, create bool) error {
	dir := filepath.Dir(tokenFile)
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return errors.New("could not create the private token directory")
		}
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return ErrLoginRequired
	}
	if err != nil {
		return errors.New("could not inspect the private token directory")
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return errors.New("token directory must be a real directory with mode 0700")
	}
	return nil
}

func privateTokenFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm() == 0600 &&
		info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}

func checkTokenDestination(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("could not inspect the token file")
	}
	if !privateTokenFile(info) {
		return errors.New("token file must be a regular file with mode 0600")
	}
	return nil
}

func loadToken(cfg Config) (*oauth2.Token, error) {
	if err := privateTokenDirectory(cfg.TokenFile, false); err != nil {
		return nil, err
	}
	info, err := os.Lstat(cfg.TokenFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrLoginRequired
	}
	if err != nil {
		return nil, errors.New("could not inspect the token file")
	}
	if !privateTokenFile(info) {
		return nil, errors.New("token file must be a regular file with mode 0600")
	}
	f, err := os.Open(cfg.TokenFile)
	if err != nil {
		return nil, errors.New("could not open the token file")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !privateTokenFile(opened) {
		return nil, errors.New("token file changed while opening it")
	}
	invalid := errors.New("token file is invalid; run transfer login again")
	if opened.Size() <= 0 || opened.Size() > maxTokenFileSize {
		return nil, invalid
	}
	dec := json.NewDecoder(io.LimitReader(f, maxTokenFileSize))
	dec.DisallowUnknownFields()
	var doc tokenDocument
	if err := dec.Decode(&doc); err != nil {
		return nil, invalid
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, invalid
	}
	if doc.Version != tokenFileVersion || !validToken(doc.Token) {
		return nil, invalid
	}
	if doc.ClientID != cfg.ClientID || doc.Email != cfg.Email || doc.Tenant != cfg.Tenant || doc.RedirectURI != cfg.RedirectURI {
		return nil, errors.New("token file does not match the configured Microsoft account and application; run transfer login again")
	}
	return doc.Token, nil
}

func saveToken(cfg Config, token *oauth2.Token) error {
	if !validToken(token) {
		return ErrLoginRequired
	}
	if err := privateTokenDirectory(cfg.TokenFile, true); err != nil {
		return err
	}
	if err := checkTokenDestination(cfg.TokenFile); err != nil {
		return err
	}
	doc := tokenDocument{
		Version:     tokenFileVersion,
		ClientID:    cfg.ClientID,
		Email:       cfg.Email,
		Tenant:      cfg.Tenant,
		RedirectURI: cfg.RedirectURI,
		Token:       token,
	}
	data, err := json.Marshal(doc)
	if err != nil || len(data)+1 > maxTokenFileSize {
		return errors.New("could not encode the token file")
	}
	dir := filepath.Dir(cfg.TokenFile)
	f, err := os.CreateTemp(dir, ".oauth-token-*")
	if err != nil {
		return errors.New("could not create the private temporary token file")
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	writeErr := errors.New("could not persist Microsoft authorization in the token file")
	if err := f.Chmod(0600); err != nil {
		return writeErr
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		return writeErr
	}
	if err := f.Sync(); err != nil {
		return writeErr
	}
	if err := f.Close(); err != nil {
		return writeErr
	}
	if err := os.Rename(f.Name(), cfg.TokenFile); err != nil {
		return writeErr
	}
	d, err := os.Open(dir)
	if err != nil {
		return writeErr
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return writeErr
	}
	return nil
}
