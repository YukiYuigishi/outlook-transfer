package mailio

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

type Cursor struct {
	UIDValidity uint32
	LastUID     uint32
}

// ScanResult advances LastUID through the entire examined UID range, including
// gaps. More indicates that the selected UIDNEXT snapshot has more ranges.
type ScanResult struct {
	UIDValidity uint32
	LastUID     uint32
	UIDs        []uint32
	More        bool
}

type Ref struct {
	UIDValidity uint32
	UID         uint32
}

type mailboxInfo struct {
	UIDValidity uint32
	UIDNext     uint32
}

const maxScanLimit = 10_000

func (c *Client) openIMAP(ctx context.Context, logger *slog.Logger) (*imapSession, error) {
	return c.openIMAPWithLifetime(ctx, ctx, logger)
}

func (c *Client) openIMAPWithLifetime(ctx, lifetime context.Context, logger *slog.Logger) (*imapSession, error) {
	logger.DebugContext(ctx, "IMAP OAuth token request started")
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	logger.DebugContext(ctx, "IMAP OAuth token request completed")
	logger.DebugContext(ctx, "IMAP connection started")
	conn, cleanup, err := dialWithLifetime(ctx, lifetime, c.cfg.IMAPAddr)
	if err != nil {
		return nil, safeError(ctx, "connect to IMAP", err)
	}
	logger.DebugContext(ctx, "IMAP connection established")
	secure := tls.Client(conn, tlsConfig(c.imapHost))
	logger.DebugContext(ctx, "IMAP TLS handshake started")
	if err := secure.HandshakeContext(ctx); err != nil {
		cleanup()
		return nil, safeError(ctx, "IMAP TLS handshake", err)
	}
	logger.DebugContext(ctx, "IMAP TLS handshake completed")
	s := newIMAPSession(secure, cleanup)
	logger.DebugContext(ctx, "IMAP authentication started")
	if err := s.authenticate(c.cfg.Email, token); err != nil {
		s.close()
		return nil, safeError(ctx, "IMAP authentication", err)
	}
	logger.DebugContext(ctx, "IMAP authentication completed")
	return s, nil
}

// scanWindow uses a finite upper bound from the selected mailbox's UIDNEXT.
// In particular, it never issues a reversed UID range such as n:* for n past
// the end of a mailbox.
func scanWindow(cursor Cursor, validity, next, limit uint32, onlyNew bool) (result ScanResult, start uint32, err error) {
	if validity == 0 || next == 0 {
		return ScanResult{}, 0, invalidResponse("invalid_uid_state")
	}
	if limit == 0 || limit > maxScanLimit {
		return ScanResult{}, 0, failure("invalid_input", "invalid_scan_window")
	}
	high := next - 1
	last := cursor.LastUID
	if cursor.UIDValidity != validity {
		last = 0
	}
	if onlyNew && cursor.UIDValidity == 0 {
		// Establish a new-only cursor exactly once. Later changes in
		// UIDVALIDITY must be rescanned, independent of initial sync mode.
		last = high
	}
	if last > high {
		return ScanResult{}, 0, invalidResponse("uidnext_regressed")
	}
	result = ScanResult{UIDValidity: validity, LastUID: last}
	if last == high {
		return result, 0, nil
	}
	start = last + 1
	result.LastUID = uint32(min(uint64(high), uint64(last)+uint64(limit)))
	result.More = result.LastUID < high
	return result, start, nil
}

func (s *imapSession) examine(mailbox string) (mailboxInfo, error) {
	s.selectedValidity = 0
	var data mailboxInfo
	observeCode := func(text string) error {
		code, arg := responseCode(text)
		switch code {
		case "UIDVALIDITY":
			n, err := parseUID(arg)
			if err != nil {
				return invalidResponse("invalid_uidvalidity")
			}
			if data.UIDValidity != 0 && data.UIDValidity != n {
				return invalidResponse("conflicting_uidvalidity")
			}
			data.UIDValidity = n
		case "UIDNEXT":
			n, err := parseUID(arg)
			if err != nil {
				return invalidResponse("invalid_uidnext")
			}
			if n < data.UIDNext {
				return invalidResponse("uidnext_regressed")
			}
			data.UIDNext = n
		case "READ-WRITE":
			return invalidResponse("mailbox_not_read_only")
		}
		return nil
	}
	completion, err := s.command("EXAMINE "+quoteMailbox(mailbox), 0, -1, func(response imapResponse) error {
		if response.kind == "OK" {
			return observeCode(response.text)
		}
		return ignoreMailboxEvent(response)
	})
	if err != nil {
		return mailboxInfo{}, err
	}
	if err := observeCode(completion); err != nil {
		return mailboxInfo{}, err
	}
	if data.UIDValidity == 0 {
		return mailboxInfo{}, invalidResponse("missing_uidvalidity")
	}
	if data.UIDNext == 0 {
		return mailboxInfo{}, invalidResponse("missing_uidnext")
	}
	s.selectedValidity = data.UIDValidity
	return data, nil
}

func (s *imapSession) discover(data mailboxInfo, cursor Cursor, limit uint32, onlyNew bool) (ScanResult, error) {
	result, start, err := scanWindow(cursor, data.UIDValidity, data.UIDNext, limit, onlyNew)
	if err != nil || start == 0 {
		return result, err
	}
	seen := make([]bool, int(result.LastUID-start)+1)
	var gotSearch bool
	_, err = s.command(fmt.Sprintf("UID SEARCH UID %d:%d", start, result.LastUID), 0, -1, func(response imapResponse) error {
		if response.kind != "SEARCH" {
			return ignoreMailboxEvent(response)
		}
		gotSearch = true
		for _, field := range strings.Fields(response.text) {
			uid, err := parseUID(field)
			if err != nil {
				return invalidResponse("invalid_search_uid")
			}
			if uid < start || uid > result.LastUID {
				return invalidResponse("search_uid_outside_window")
			}
			seen[uid-start] = true
		}
		return nil
	})
	if err != nil {
		return ScanResult{}, err
	}
	if !gotSearch {
		// A successful tag without a SEARCH response is not evidence that
		// the range was empty; do not advance the durable cursor.
		return ScanResult{}, invalidResponse("missing_search_response")
	}
	for i, present := range seen {
		if present {
			result.UIDs = append(result.UIDs, start+uint32(i))
		}
	}
	return result, nil
}

func imapError(ctx context.Context, operation string, err error) error {
	if nilError(err) {
		return safeError(ctx, operation, err)
	}
	for _, sentinel := range []error{ErrMessageGone, ErrUIDValidityChanged, ErrMessageTooLarge} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	return safeError(ctx, operation, err)
}

// Discover reads only UID metadata, in a read-only examined mailbox.
func (c *Client) Discover(ctx context.Context, mailbox string, cursor Cursor, limit uint32, onlyNew bool) (ScanResult, error) {
	if !validMailbox(mailbox) || limit == 0 || limit > maxScanLimit {
		return ScanResult{}, operationFailure("IMAP UID search", "invalid_input", "invalid_mailbox_or_scan_window")
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	logger := c.logger.With("mail_operation", "discover")
	s, err := c.openIMAP(ctx, logger)
	if err != nil {
		return ScanResult{}, err
	}
	defer s.close()
	logger.DebugContext(ctx, "IMAP EXAMINE started")
	data, err := s.examine(mailbox)
	if err != nil {
		return ScanResult{}, imapError(ctx, "examine IMAP mailbox", err)
	}
	logger.DebugContext(ctx, "IMAP EXAMINE completed", "uid_validity", data.UIDValidity, "uid_next", data.UIDNext)
	logger.DebugContext(ctx, "IMAP UID search started", "cursor_uid_validity", cursor.UIDValidity, "cursor_last_uid", cursor.LastUID, "limit", limit, "only_new", onlyNew)
	result, err := s.discover(data, cursor, limit, onlyNew)
	if err != nil {
		return ScanResult{}, imapError(ctx, "IMAP UID search", err)
	}
	logger.DebugContext(ctx, "IMAP UID search completed", "uid_validity", result.UIDValidity, "last_uid", result.LastUID, "matched_count", len(result.UIDs), "more", result.More)
	return result, nil
}

func (s *imapSession) fetchSize(uid uint32) (int64, error) {
	var observedUID bool
	var size int64 = -1
	_, err := s.command(fmt.Sprintf("UID FETCH %d (UID RFC822.SIZE)", uid), uid, -1, func(response imapResponse) error {
		f := response.fetch
		if f == nil {
			return ignoreMailboxEvent(response)
		}
		if f.uid == uid {
			observedUID = true
		}
		if !f.hasSize {
			return nil // unsolicited flag change
		}
		if f.uid == 0 {
			return invalidResponse("missing_fetch_uid")
		}
		if f.uid != uid {
			return invalidResponse("unexpected_fetch_uid")
		}
		size = f.size
		return nil
	})
	if err != nil {
		return 0, err
	}
	if size < 0 {
		if observedUID {
			return 0, invalidResponse("missing_message_size")
		}
		return 0, ErrMessageGone
	}
	return size, nil
}

func (s *imapSession) fetchBody(uid uint32, maxBytes int64) ([]byte, error) {
	var raw []byte
	var gotBody bool
	_, err := s.command(fmt.Sprintf("UID FETCH %d (UID BODY.PEEK[])", uid), uid, maxBytes, func(response imapResponse) error {
		f := response.fetch
		if f == nil {
			return ignoreMailboxEvent(response)
		}
		if f.hasSize {
			if f.uid == 0 {
				return invalidResponse("missing_fetch_uid")
			}
			if f.uid != uid {
				return invalidResponse("unexpected_fetch_uid")
			}
		}
		if !f.bodyField {
			return nil // unsolicited flag change
		}
		if gotBody {
			return invalidResponse("duplicate_body")
		}
		if f.uid == 0 {
			return invalidResponse("missing_fetch_uid")
		}
		if f.uid != uid {
			return invalidResponse("unexpected_fetch_uid")
		}
		if !f.hasBody {
			return invalidResponse("nil_body")
		}
		raw, gotBody = f.body, true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !gotBody {
		// The size fetch saw the message one command ago. Retry rather than
		// silently declaring it gone on an incomplete body response.
		return nil, invalidResponse("missing_body_response")
	}
	return raw, nil
}

// Exchange can report an estimated RFC822.SIZE rather than the size of the
// complete serialized message. Keep the estimate for diagnostics, but enforce
// the byte limit on the BODY[] literal itself. The parser reads the complete
// declared literal and requires the exact UID and a successful tagged reply.
func (c *Client) fetchMessage(ctx context.Context, logger *slog.Logger, s *imapSession, uid uint32) ([]byte, error) {
	logger.DebugContext(ctx, "IMAP UID size fetch started")
	size, err := s.fetchSize(uid)
	if err != nil {
		return nil, imapError(ctx, "IMAP UID size fetch", err)
	}
	logger.DebugContext(ctx, "IMAP UID size fetch completed", "advertised_bytes", size)
	logger.DebugContext(ctx, "IMAP UID body fetch started", "max_message_bytes", c.cfg.MaxMessageBytes)
	raw, err := s.fetchBody(uid, c.cfg.MaxMessageBytes)
	if err != nil {
		return nil, imapError(ctx, "IMAP UID body fetch", err)
	}
	logger.DebugContext(ctx, "IMAP UID body fetch completed", "advertised_bytes", size, "actual_bytes", len(raw), "size_matches", int64(len(raw)) == size)
	return raw, nil
}

// Fetch revalidates the UID namespace before reading the exact message. It
// reads RFC822.SIZE for message existence and diagnostics, then reads
// BODY.PEEK[] without setting Seen.
func (c *Client) Fetch(ctx context.Context, mailbox string, ref Ref) ([]byte, error) {
	if !validMailbox(mailbox) || ref.UIDValidity == 0 || ref.UID == 0 {
		return nil, operationFailure("examine IMAP mailbox", "invalid_input", "invalid_mailbox_or_message_reference")
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	logger := c.logger.With("mail_operation", "fetch", "uid", ref.UID, "uid_validity", ref.UIDValidity)
	s, err := c.openIMAP(ctx, logger)
	if err != nil {
		return nil, err
	}
	defer s.close()
	logger.DebugContext(ctx, "IMAP EXAMINE started")
	data, err := s.examine(mailbox)
	if err != nil {
		return nil, imapError(ctx, "examine IMAP mailbox", err)
	}
	logger.DebugContext(ctx, "IMAP EXAMINE completed", "mailbox_uid_validity", data.UIDValidity, "uid_next", data.UIDNext)
	if data.UIDValidity != ref.UIDValidity {
		return nil, ErrUIDValidityChanged
	}
	if ref.UID >= data.UIDNext {
		return nil, ErrMessageGone
	}
	return c.fetchMessage(ctx, logger, s, ref.UID)
}
