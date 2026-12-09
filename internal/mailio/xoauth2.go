package mailio

import (
	"net/smtp"
	"strings"
)

// The IMAP and SMTP clients each use a fresh SASL exchange for the account
// whose delegated token was obtained by the interactive OAuth client.
type xoauth2 struct {
	user, token string
	challenged  bool
}

func (a *xoauth2) Start() (string, []byte, error) {
	return "XOAUTH2", []byte("user=" + a.user + "\x01auth=Bearer " + a.token + "\x01\x01"), nil
}

func (a *xoauth2) Next(_ []byte) ([]byte, error) {
	if a.challenged {
		return nil, failure("authentication_error", "repeated_auth_challenge")
	}
	a.challenged = true
	// A failed OAuth exchange may require an empty response to its final
	// challenge. Never interpret or return the server's challenge text.
	return []byte{}, nil
}

type smtpXOAUTH2 struct {
	xoauth2
	host string
}

func (a *smtpXOAUTH2) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS || !strings.EqualFold(a.host, server.Name) {
		return "", nil, failure("tls_error", "peer_not_verified")
	}
	for _, mechanism := range server.Auth {
		if strings.EqualFold(mechanism, "XOAUTH2") {
			return a.xoauth2.Start()
		}
	}
	return "", nil, failure("authentication_error", "xoauth2_unavailable")
}

func (a *smtpXOAUTH2) Next(challenge []byte, more bool) ([]byte, error) {
	if !more {
		if a.challenged {
			return nil, failure("authentication_error", "unexpected_auth_success")
		}
		return nil, nil
	}
	return a.xoauth2.Next(challenge)
}
