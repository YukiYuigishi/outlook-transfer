package mailio

// A deliberately small IMAP4 client for EXAMINE, UID SEARCH and UID FETCH.
// The only other command is SASL authentication. No mailbox-mutating command
// is exposed. Unknown response shapes fail without advancing the cursor.

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"unicode/utf16"
)

const maxIMAPLine = 128 * 1024 // enough for a full maximum-size UID search window

var errIMAPResponse = errors.New("invalid or unsupported IMAP response")

type imapSession struct {
	conn             net.Conn
	reader           *bufio.Reader
	abort            func()
	tag              uint64
	selectedValidity uint32
}

func newIMAPSession(conn net.Conn, cleanup func()) *imapSession {
	return &imapSession{conn: conn, reader: bufio.NewReaderSize(conn, 16*1024), abort: cleanup}
}

func (s *imapSession) close() { s.abort() }

func (s *imapSession) readLine() (string, error) {
	var line []byte
	for {
		part, err := s.reader.ReadSlice('\n')
		if len(line)+len(part) > maxIMAPLine {
			return "", invalidResponse("line_too_long")
		}
		line = append(line, part...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return "", err
		}
		break
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return "", invalidResponse("line_missing_crlf")
	}
	text := string(line[:len(line)-2])
	if strings.ContainsAny(text, "\x00\r\n") {
		return "", invalidResponse("invalid_line_characters")
	}
	return text, nil
}

func (s *imapSession) writeLine(line string) error {
	if len(line) > maxIMAPLine || strings.ContainsAny(line, "\x00\r\n") {
		return failure("invalid_input", "invalid_imap_command")
	}
	line += "\r\n"
	n, err := io.WriteString(s.conn, line)
	if err == nil && n != len(line) {
		err = io.ErrShortWrite
	}
	return err
}

func (s *imapSession) nextTag() string {
	s.tag++
	return fmt.Sprintf("A%06d", s.tag)
}

func field(text string) (head, tail string) {
	head, tail, _ = strings.Cut(strings.TrimLeft(text, " "), " ")
	return head, strings.TrimLeft(tail, " ")
}

func parseNumber(text string, bits int) (uint64, error) {
	if text == "" {
		return 0, invalidResponse("missing_number")
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0, invalidResponse("invalid_number")
		}
	}
	n, err := strconv.ParseUint(text, 10, bits)
	if err != nil {
		return 0, invalidResponse("number_out_of_range")
	}
	return n, nil
}

func parseUID(text string) (uint32, error) {
	n, err := parseNumber(text, 32)
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, invalidResponse("zero_uid")
	}
	return uint32(n), nil
}

func responseCode(text string) (code, arg string) {
	if !strings.HasPrefix(text, "[") {
		return "", ""
	}
	i := strings.IndexByte(text, ']')
	if i < 2 {
		return "!INVALID", ""
	}
	code, arg = field(text[1:i])
	return strings.ToUpper(code), arg
}

func taggedCompletion(line, tag string) (string, error) {
	actualTag, rest := field(line)
	status, text := field(rest)
	if actualTag != tag {
		return "", invalidResponse("tag_mismatch")
	}
	switch strings.ToUpper(status) {
	case "OK":
		return text, nil
	case "NO":
		return "", failure("command_rejected", "tagged_no")
	case "BAD":
		return "", failure("command_rejected", "tagged_bad")
	default:
		return "", invalidResponse("unexpected_tag_status")
	}
}

func (s *imapSession) authenticate(user, token string) error {
	line, err := s.readLine()
	if err != nil {
		return err
	}
	greeting, ok := strings.CutPrefix(line, "* ")
	status, text := field(greeting)
	if !ok || !strings.EqualFold(status, "OK") {
		return failure("authentication_error", "greeting_rejected")
	}
	code, caps := responseCode(text)
	if code == "!INVALID" {
		return invalidResponse("malformed_response_code")
	}
	var initialResponse bool
	if code == "CAPABILITY" {
		for _, capability := range strings.Fields(caps) {
			initialResponse = initialResponse || strings.EqualFold(capability, "SASL-IR")
		}
	}
	auth := &xoauth2{user: user, token: token}
	mechanism, payload, err := auth.Start()
	if err != nil {
		return err
	}
	encoded := base64.StdEncoding.EncodeToString(payload)
	tag := s.nextTag()
	command := tag + " AUTHENTICATE " + mechanism
	sent := initialResponse
	if initialResponse {
		command += " " + encoded
	}
	if err := s.writeLine(command); err != nil {
		return err
	}
	var rejected bool
	for {
		line, err := s.readLine()
		if err != nil {
			return err
		}
		if continuation, ok := strings.CutPrefix(line, "+"); ok {
			if continuation != "" && continuation[0] != ' ' {
				return invalidResponse("malformed_auth_continuation")
			}
			if !sent {
				if strings.TrimSpace(continuation) != "" && strings.TrimSpace(continuation) != "=" {
					return invalidResponse("unexpected_initial_auth_challenge")
				}
				if err := s.writeLine(encoded); err != nil {
					return err
				}
				sent = true
				continue
			}
			if rejected {
				return invalidResponse("repeated_auth_challenge")
			}
			rejected = true
			// XOAUTH2's failure challenge may require an empty final reply.
			// Do not include the challenge text in returned errors.
			if err := s.writeLine(""); err != nil {
				return err
			}
			continue
		}
		if untagged, ok := strings.CutPrefix(line, "* "); ok {
			response, err := s.parseUntagged(untagged, 0, -1)
			if err != nil {
				return err
			}
			if err := ignoreMailboxEvent(response); err != nil {
				return err
			}
			continue
		}
		if _, err := taggedCompletion(line, tag); err != nil {
			return err
		}
		if !sent || rejected {
			return failure("authentication_error", "auth_exchange_incomplete")
		}
		return nil
	}
}

type fetchedMessage struct {
	uid       uint32
	size      int64
	hasSize   bool
	body      []byte
	bodyField bool
	hasBody   bool
}

type imapResponse struct {
	kind  string
	text  string
	fetch *fetchedMessage
}

func (s *imapSession) parseUntagged(text string, expectedUID uint32, maxBody int64) (imapResponse, error) {
	first, rest := field(text)
	kind := strings.ToUpper(first)
	switch kind {
	case "OK", "NO", "BAD", "CAPABILITY", "FLAGS", "SEARCH":
		return imapResponse{kind: kind, text: rest}, nil
	case "BYE":
		return imapResponse{}, failure("connection_closed", "server_bye")
	}
	seq, err := parseNumber(first, 32)
	if err != nil {
		return imapResponse{}, invalidResponse("unsupported_untagged_response")
	}
	command, text := field(rest)
	kind = strings.ToUpper(command)
	switch kind {
	case "EXISTS", "RECENT", "EXPUNGE":
		if text != "" || (kind == "EXPUNGE" && seq == 0) {
			return imapResponse{}, invalidResponse("malformed_mailbox_event")
		}
		return imapResponse{kind: kind}, nil
	case "FETCH":
		if seq == 0 {
			return imapResponse{}, invalidResponse("zero_fetch_sequence")
		}
		fetch, err := s.parseFetch(text, expectedUID, maxBody)
		if err != nil {
			return imapResponse{}, err
		}
		return imapResponse{kind: "FETCH", fetch: fetch}, nil
	default:
		return imapResponse{}, invalidResponse("unsupported_untagged_response")
	}
}

func ignoreMailboxEvent(response imapResponse) error {
	switch response.kind {
	case "OK", "NO", "BAD", "CAPABILITY", "FLAGS", "EXISTS", "RECENT", "EXPUNGE":
		return nil
	case "FETCH":
		if !response.fetch.hasSize && !response.fetch.bodyField {
			return nil
		}
	}
	return invalidResponse("unexpected_mailbox_event")
}

func (s *imapSession) checkSelectedValidity(text string) error {
	code, arg := responseCode(text)
	switch code {
	case "!INVALID":
		return invalidResponse("malformed_response_code")
	case "UIDVALIDITY":
		n, err := parseUID(arg)
		if err != nil {
			return invalidResponse("invalid_uidvalidity")
		}
		if s.selectedValidity != 0 && n != s.selectedValidity {
			return ErrUIDValidityChanged
		}
	case "READ-WRITE":
		return invalidResponse("mailbox_not_read_only")
	}
	return nil
}

func (s *imapSession) command(command string, expectedUID uint32, maxBody int64, visit func(imapResponse) error) (string, error) {
	tag := s.nextTag()
	if err := s.writeLine(tag + " " + command); err != nil {
		return "", err
	}
	for {
		line, err := s.readLine()
		if err != nil {
			return "", err
		}
		if untagged, ok := strings.CutPrefix(line, "* "); ok {
			response, err := s.parseUntagged(untagged, expectedUID, maxBody)
			if err != nil {
				return "", err
			}
			if response.kind == "OK" {
				if err := s.checkSelectedValidity(response.text); err != nil {
					return "", err
				}
			}
			if err := visit(response); err != nil {
				return "", err
			}
			if response.fetch != nil && response.fetch.bodyField {
				// An exact-UID body fetch has one body. Do not allocate a
				// second full buffer on an unexpected duplicate response.
				maxBody = -1
			}
			continue
		}
		completion, err := taggedCompletion(line, tag)
		if err != nil {
			return "", err
		}
		if err := s.checkSelectedValidity(completion); err != nil {
			return "", err
		}
		return completion, nil
	}
}

// fetchParser handles the attribute list of a single FETCH response. A
// literal may appear before or after UID. Continuation lines are parsed only
// after exactly the declared number of bytes has been read.
type fetchParser struct {
	session *imapSession
	text    string
}

func (p *fetchParser) trim() { p.text = strings.TrimLeft(p.text, " ") }

func (p *fetchParser) take(ch byte) bool {
	p.trim()
	if len(p.text) != 0 && p.text[0] == ch {
		p.text = p.text[1:]
		return true
	}
	return false
}

func (p *fetchParser) atom() (string, error) {
	p.trim()
	i := strings.IndexAny(p.text, " ()\"{\t")
	if i < 0 {
		i = len(p.text)
	}
	if i == 0 {
		return "", invalidResponse("missing_fetch_atom")
	}
	result := p.text[:i]
	p.text = p.text[i:]
	return result, nil
}

func (p *fetchParser) skipFlatList() error {
	if !p.take('(') {
		return invalidResponse("missing_fetch_list")
	}
	for !p.take(')') {
		if _, err := p.atom(); err != nil {
			return err
		}
	}
	return nil
}

func (p *fetchParser) quoted() ([]byte, error) {
	if !p.take('"') {
		return nil, invalidResponse("missing_quoted_fetch_value")
	}
	var out []byte
	for len(p.text) != 0 {
		ch := p.text[0]
		p.text = p.text[1:]
		if ch == '"' {
			return out, nil
		}
		if ch == '\\' {
			if len(p.text) == 0 || (p.text[0] != '\\' && p.text[0] != '"') {
				return nil, invalidResponse("invalid_quoted_escape")
			}
			ch = p.text[0]
			p.text = p.text[1:]
		}
		out = append(out, ch)
	}
	return nil, invalidResponse("unterminated_quoted_fetch_value")
}

func (p *fetchParser) body(maxBytes int64) ([]byte, bool, error) {
	p.trim()
	if len(p.text) == 0 {
		return nil, false, invalidResponse("missing_body_value")
	}
	if p.text[0] == '{' {
		// A server literal marker must be the exact suffix before CRLF,
		// with a decimal nonnegative byte count and no other modifiers.
		if !strings.HasSuffix(p.text, "}") {
			return nil, false, invalidResponse("malformed_literal_marker")
		}
		n, err := parseNumber(p.text[1:len(p.text)-1], 63)
		if err != nil {
			return nil, false, invalidResponse("invalid_literal_length")
		}
		if int64(n) > maxBytes {
			return nil, false, ErrMessageTooLarge
		}
		raw := make([]byte, int(n))
		if read, err := io.ReadFull(p.session.reader, raw); err != nil {
			diagnostic := classifyError(err)
			diagnostic.detail = "literal_read_failed"
			diagnostic.sizes = &sizeComparison{expected: int64(n), actual: int64(read)}
			return nil, false, diagnostic
		}
		p.text, err = p.session.readLine()
		return raw, true, err
	}
	if p.text[0] == '"' {
		raw, err := p.quoted()
		if int64(len(raw)) > maxBytes {
			return nil, false, ErrMessageTooLarge
		}
		return raw, true, err
	}
	value, err := p.atom()
	if err != nil || !strings.EqualFold(value, "NIL") {
		return nil, false, invalidResponse("unsupported_body_value")
	}
	return nil, false, nil
}

func (s *imapSession) parseFetch(text string, expectedUID uint32, maxBody int64) (*fetchedMessage, error) {
	p := fetchParser{session: s, text: text}
	if !p.take('(') {
		return nil, invalidResponse("missing_fetch_list")
	}
	f := new(fetchedMessage)
	fields := 0
	for !p.take(')') {
		name, err := p.atom()
		if err != nil || len(p.text) == 0 || p.text[0] != ' ' {
			return nil, invalidResponse("malformed_fetch_attribute")
		}
		fields++
		switch strings.ToUpper(name) {
		case "UID":
			if f.uid != 0 {
				return nil, invalidResponse("duplicate_fetch_uid")
			}
			value, err := p.atom()
			if err != nil {
				return nil, err
			}
			f.uid, err = parseUID(value)
			if err != nil {
				return nil, invalidResponse("invalid_fetch_uid")
			}
		case "RFC822.SIZE":
			if f.hasSize {
				return nil, invalidResponse("duplicate_message_size")
			}
			value, err := p.atom()
			if err != nil {
				return nil, err
			}
			size, err := parseNumber(value, 63)
			if err != nil {
				return nil, invalidResponse("invalid_message_size")
			}
			f.size, f.hasSize = int64(size), true
		case "BODY[]":
			if f.bodyField {
				return nil, invalidResponse("duplicate_body")
			}
			if maxBody < 0 || expectedUID == 0 {
				return nil, invalidResponse("unexpected_body_attribute")
			}
			if f.uid != 0 && f.uid != expectedUID {
				return nil, invalidResponse("unexpected_fetch_uid")
			}
			f.bodyField = true
			f.body, f.hasBody, err = p.body(maxBody)
			if err != nil {
				if errors.Is(err, ErrMessageTooLarge) && f.uid == 0 {
					// UID may follow the oversized literal. Its identity
					// is then unknown: don't permanently skip this UID.
					return nil, invalidResponse("oversize_body_without_uid")
				}
				return nil, err
			}
		case "FLAGS", "MODSEQ":
			if err := p.skipFlatList(); err != nil {
				return nil, err
			}
		case "INTERNALDATE":
			if _, err := p.quoted(); err != nil {
				return nil, err
			}
		default:
			// Do not expose the unrecognized attribute name; it can contain
			// arbitrary remote text.
			return nil, invalidResponse("unsupported_fetch_attribute")
		}
		if len(p.text) == 0 || (p.text[0] != ' ' && p.text[0] != ')') {
			return nil, invalidResponse("malformed_fetch_separator")
		}
	}
	if fields == 0 || strings.TrimSpace(p.text) != "" {
		return nil, invalidResponse("malformed_fetch_list")
	}
	return f, nil
}

// IMAP4rev1 uses modified UTF-7 for mailbox names. Quote that representation
// so names containing spaces or quotes never change command structure.
func quoteMailbox(name string) string {
	var out strings.Builder
	out.WriteByte('"')
	var nonASCII []rune
	flush := func() {
		if len(nonASCII) == 0 {
			return
		}
		codeUnits := utf16.Encode(nonASCII)
		raw := make([]byte, 2*len(codeUnits))
		for i, n := range codeUnits {
			raw[2*i], raw[2*i+1] = byte(n>>8), byte(n)
		}
		out.WriteByte('&')
		out.WriteString(strings.ReplaceAll(base64.RawStdEncoding.EncodeToString(raw), "/", ","))
		out.WriteByte('-')
		nonASCII = nonASCII[:0]
	}
	for _, r := range name {
		if r < 0x20 || r > 0x7e {
			nonASCII = append(nonASCII, r)
			continue
		}
		flush()
		switch r {
		case '&':
			out.WriteString("&-")
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		default:
			out.WriteRune(r)
		}
	}
	flush()
	out.WriteByte('"')
	return out.String()
}
