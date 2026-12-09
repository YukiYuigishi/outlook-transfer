// Package auth implements interactive Microsoft OAuth authorization for an
// explicitly configured mailbox and subsequent access-token refreshes.
package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"
)

const (
	defaultRedirectURI = "http://127.0.0.1:51234"
	loginTimeout       = 10 * time.Minute
	tokenTimeout       = 30 * time.Second
)

// Config identifies an authorized public-client registration and mailbox. The
// redirect URI must be registered on the application in Microsoft Entra.
type Config struct {
	ClientID    string
	Email       string
	Tenant      string
	RedirectURI string
	TokenFile   string
}

var (
	clientIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	tenantPattern   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$`)
)

func normalizeConfig(cfg Config) (Config, error) {
	cfg.ClientID = strings.ToLower(strings.TrimSpace(cfg.ClientID))
	if !clientIDPattern.MatchString(cfg.ClientID) {
		return Config{}, errors.New("CLIENT_ID must be a registered Microsoft application ID")
	}
	cfg.Email = strings.TrimSpace(cfg.Email)
	addr, err := mail.ParseAddress(cfg.Email)
	if err != nil || addr.Name != "" || addr.Address != cfg.Email {
		return Config{}, errors.New("FORWARD_FROM_EMAIL must be a single mailbox address")
	}
	cfg.Tenant = strings.ToLower(strings.TrimSpace(cfg.Tenant))
	if cfg.Tenant == "" {
		cfg.Tenant = "common"
	}
	if !tenantPattern.MatchString(cfg.Tenant) || len(cfg.Tenant) > 253 || strings.Contains(cfg.Tenant, "..") {
		return Config{}, errors.New("invalid Microsoft tenant")
	}
	if cfg.RedirectURI == "" {
		cfg.RedirectURI = defaultRedirectURI
	}
	if _, err := parseRedirect(cfg.RedirectURI); err != nil {
		return Config{}, err
	}
	if strings.TrimSpace(cfg.TokenFile) == "" {
		return Config{}, errors.New("token file path is required")
	}
	cfg.TokenFile, err = filepath.Abs(cfg.TokenFile)
	if err != nil {
		return Config{}, errors.New("invalid token file path")
	}
	return cfg, nil
}

func parseRedirect(raw string) (*url.URL, error) {
	invalid := errors.New("OAuth redirect URI must use http://127.0.0.1 with an explicit port and no query or fragment")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" ||
		u.Hostname() != "127.0.0.1" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.Contains(raw, "#") || u.EscapedPath() != u.Path {
		return nil, invalid
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || u.Host != net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) {
		return nil, invalid
	}
	return u, nil
}

func oauthConfig(cfg Config) *oauth2.Config {
	base := "https://login.microsoftonline.com/" + cfg.Tenant + "/oauth2/v2.0/"
	return &oauth2.Config{
		ClientID:    cfg.ClientID,
		RedirectURL: cfg.RedirectURI,
		Endpoint: oauth2.Endpoint{
			AuthURL:   base + "authorize",
			TokenURL:  base + "token",
			AuthStyle: oauth2.AuthStyleInParams,
		},
		Scopes: []string{
			"https://outlook.office.com/IMAP.AccessAsUser.All",
			"https://outlook.office.com/SMTP.Send",
			"offline_access",
		},
	}
}

func tokenHTTPClient() *http.Client {
	return &http.Client{
		Timeout: tokenTimeout,
		// Never follow redirects with authorization-code or refresh-token data.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func authorizationURL(cfg Config, oauth *oauth2.Config, state, verifier string) string {
	return oauth.AuthCodeURL(state,
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("login_hint", cfg.Email),
		oauth2.SetAuthURLParam("response_mode", "query"),
		oauth2.SetAuthURLParam("prompt", "select_account"),
	)
}

// Login starts a short-lived loopback callback listener and displays the
// Microsoft authorization URL. It exchanges the code only after validating
// state, then saves the token in the private token file. It must be invoked by
// the account owner, with the forwarding service stopped.
func Login(ctx context.Context, cfg Config, out io.Writer) error {
	cfg, err := normalizeConfig(cfg)
	if err != nil {
		return err
	}
	if err := privateTokenDirectory(cfg.TokenFile, true); err != nil {
		return err
	}
	if err := checkTokenDestination(cfg.TokenFile); err != nil {
		return err
	}
	redirect, err := parseRedirect(cfg.RedirectURI)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()

	// Generate independent, cryptographically random state and PKCE verifier.
	state, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	cb := newCallback(redirect, state)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", redirect.Host)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("could not open the OAuth loopback listener; check the configured port")
	}
	server := &http.Server{
		Handler:           cb,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    32 << 10,
		// HTTP parser errors may include authorization callback request details.
		// Keep them out of application logs, without installing a global logger.
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
	}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.Serve(listener) }()
	defer func() {
		shutdownCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
		}
	}()

	oauth := oauthConfig(cfg)
	if _, err := fmt.Fprintf(out, "Open this URL in your browser and authorize the configured Microsoft account:\n%s\n", authorizationURL(cfg, oauth, state, verifier)); err != nil {
		return errors.New("could not display the Microsoft authorization URL")
	}

	var result callbackResult
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-serverErr:
		return errors.New("OAuth loopback listener stopped unexpectedly")
	case result = <-cb.done:
	}
	if result.err != nil {
		return result.err
	}
	token, err := exchangeCode(ctx, oauth, tokenHTTPClient(), result.code, verifier)
	if err != nil {
		return err
	}
	if err := saveToken(cfg, token); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Microsoft authorization saved. You can now start the forwarding service.")
	if err != nil {
		return errors.New("authorization saved, but could not display the completion message")
	}
	return nil
}

func exchangeCode(ctx context.Context, oauth *oauth2.Config, client *http.Client, code, verifier string) (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
	token, err := oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not exchange the Microsoft authorization code; run transfer login again")
	}
	if !validToken(token) || !token.Expiry.After(time.Now()) {
		return nil, errors.New("could not obtain usable access and refresh tokens from Microsoft; check the delegated permissions and run transfer login again")
	}
	return token, nil
}

type callbackResult struct {
	code string
	err  error
}

type callback struct {
	host     string
	path     string
	state    string
	accepted atomic.Bool
	done     chan callbackResult
}

func newCallback(redirect *url.URL, state string) *callback {
	path := redirect.Path
	if path == "" {
		path = "/"
	}
	return &callback{host: redirect.Host, path: path, state: state, done: make(chan callbackResult, 1)}
}

func (cb *callback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.Host != cb.host || r.URL.Path != cb.path {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	state := query["state"]
	if err != nil || len(state) != 1 || subtle.ConstantTimeCompare([]byte(state[0]), []byte(cb.state)) != 1 {
		http.Error(w, "Invalid authorization state", http.StatusBadRequest)
		return
	}
	code, providerError := query["code"], query["error"]
	var result callbackResult
	status := http.StatusOK
	message := "Authorization response received. Return to the terminal.\n"
	switch {
	case len(code) == 1 && code[0] != "" && len(providerError) == 0:
		result.code = code[0]
	case len(providerError) == 1 && providerError[0] != "" && len(code) == 0:
		result.err = errors.New("authorization was not granted by Microsoft; run transfer login again")
		status = http.StatusBadRequest
		message = "Authorization was not granted. Return to the terminal.\n"
	default:
		http.Error(w, "Invalid authorization response", http.StatusBadRequest)
		return
	}
	if !cb.accepted.CompareAndSwap(false, true) {
		http.Error(w, "Authorization response already received", http.StatusConflict)
		return
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message)
	cb.done <- result
}
