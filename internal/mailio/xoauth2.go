package mailio

import (
	"errors"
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
		return nil, errors.New("unexpected repeated XOAUTH2 challenge")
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
		return "", nil, errors.New("XOAUTH2 requires verified TLS to the configured host")
	}
	for _, mechanism := range server.Auth {
		if strings.EqualFold(mechanism, "XOAUTH2") {
			return a.xoauth2.Start()
		}
	}
	return "", nil, errors.New("SMTP server does not advertise XOAUTH2")
}

func (a *smtpXOAUTH2) Next(challenge []byte, more bool) ([]byte, error) {
	if !more {
		if a.challenged {
			return nil, errors.New("unexpected successful XOAUTH2 result after rejection")
		}
		return nil, nil
	}
	return a.xoauth2.Next(challenge)
}
