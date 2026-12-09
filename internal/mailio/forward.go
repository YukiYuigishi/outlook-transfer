package mailio

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/ianaindex"
)

const (
	fallbackSubject    = "Forwarded Outlook message"
	maxMIMEHeaderBytes = 64 * 1024
	maxInlineText      = 32 * 1024 * 1024
	maxMIMEDepth       = 16
	maxMIMEParts       = 1000
)

var errInlineMIME = errors.New("message cannot be safely forwarded inline")

func readForwardMessage(raw []byte) (*mail.Message, error) {
	prefix := raw[:min(len(raw), maxMIMEHeaderBytes)]
	if !bytes.Contains(prefix, []byte("\r\n\r\n")) && !bytes.Contains(prefix, []byte("\n\n")) {
		return nil, errInlineMIME
	}
	return mail.ReadMessage(bytes.NewReader(raw))
}

func readCharset(charset string, r io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return r, nil
	default:
		encoding, err := ianaindex.MIME.Encoding(charset)
		if err != nil || encoding == nil {
			return nil, errInlineMIME
		}
		return encoding.NewDecoder().Reader(r), nil
	}
}

func safeHeaderText(value string, limit int) string {
	decoded, err := (&mime.WordDecoder{CharsetReader: readCharset}).DecodeHeader(value)
	if err != nil {
		decoded = value
	}
	decoded = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsGraphic(r) {
			return ' '
		}
		return r
	}, decoded)
	decoded = strings.Join(strings.Fields(decoded), " ")
	runes := []rune(decoded)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return decoded
}

// Parse only the bounded original header for the subject.
func forwardSubject(raw []byte) string {
	message, err := readForwardMessage(raw)
	if err != nil {
		return fallbackSubject
	}
	subject := safeHeaderText(message.Header.Get("Subject"), 80)
	if subject == "" {
		return fallbackSubject
	}
	return mime.BEncoding.Encode("UTF-8", "Fwd: "+subject)
}

func forwardedInfo(header mail.Header) string {
	var b strings.Builder
	b.WriteString("---------- Forwarded message ---------\r\n")
	for _, name := range []string{"From", "Date", "Subject", "To", "Cc"} {
		if value := safeHeaderText(header.Get(name), 512); value != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", name, value)
		}
	}
	b.WriteString("\r\n")
	return b.String()
}

func messageID(deliveryID string) string {
	return fmt.Sprintf("<%x@outlook-transfer.invalid>", sha256.Sum256([]byte(deliveryID)))
}

// A streaming Base64 encoder with SMTP-safe line lengths.
func writeBase64Lines(w io.Writer, raw io.Reader) error {
	lines := &base64Lines{w: w}
	encoder := base64.NewEncoder(base64.StdEncoding, lines)
	if _, err := io.Copy(encoder, raw); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	if lines.column != 0 {
		_, err := io.WriteString(w, "\r\n")
		return err
	}
	return nil
}

type base64Lines struct {
	w      io.Writer
	column int
}

func (w *base64Lines) Write(p []byte) (int, error) {
	total := 0
	for len(p) != 0 {
		if w.column == 76 {
			if _, err := io.WriteString(w.w, "\r\n"); err != nil {
				return total, err
			}
			w.column = 0
		}
		n := min(len(p), 76-w.column)
		written, err := w.w.Write(p[:n])
		total += written
		w.column += written
		if err != nil {
			return total, err
		}
		if written != n {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}

func decodeTransfer(encoding string, r io.Reader) (io.Reader, error) {
	switch encoding {
	case "", "7bit", "8bit", "binary":
		return r, nil
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, r), nil
	case "quoted-printable":
		return quotedprintable.NewReader(r), nil
	default:
		return nil, errInlineMIME
	}
}

// Inline information is escaped and placed inside the body of a full HTML
// document, or before the original markup if it is an HTML fragment.
var htmlBody = regexp.MustCompile(`(?i)<body(?:[\s]+(?:[^>"']|"[^"]*"|'[^']*')*)?>`)

func prependHTML(body []byte, info string) []byte {
	block := []byte("<div>" + strings.ReplaceAll(html.EscapeString(strings.TrimSpace(info)), "\r\n", "<br>\r\n") + "</div><br>\r\n")
	at := 0
	if tag := htmlBody.FindIndex(body); tag != nil {
		at = tag[1]
	}
	return slices.Concat(body[:at], block, body[at:])
}

// Only MIME entity headers are retained; no original sender, recipient,
// authentication or routing fields are copied into the new message.
func entityHeaders(original textproto.MIMEHeader) (textproto.MIMEHeader, string, map[string]string, bool, error) {
	header := make(textproto.MIMEHeader)
	for _, name := range []string{"Content-Type", "Content-Disposition", "Content-Transfer-Encoding", "Content-ID", "Content-Description", "Content-Language", "Content-Location"} {
		if values := original.Values(name); len(values) > 1 {
			return nil, "", nil, false, errInlineMIME
		} else if len(values) == 1 {
			header.Set(name, values[0])
		}
	}
	contentType := header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/plain"
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.Contains(mediaType, "/") {
		return nil, "", nil, false, errInlineMIME
	}
	header.Set("Content-Type", mime.FormatMediaType(mediaType, params))
	attachment := params["name"] != ""
	if disposition := header.Get("Content-Disposition"); disposition != "" {
		kind, options, err := mime.ParseMediaType(disposition)
		if err != nil {
			return nil, "", nil, false, errInlineMIME
		}
		header.Set("Content-Disposition", mime.FormatMediaType(kind, options))
		attachment = attachment || kind != "inline" || options["filename"] != ""
	}
	for key, values := range header {
		for _, value := range values {
			if len(key)+2+len(value) > 998 || strings.IndexFunc(value, func(r rune) bool { return r < 32 && r != '\t' || r > 126 }) >= 0 {
				return nil, "", nil, false, errInlineMIME
			}
		}
	}
	return header, mediaType, params, attachment, nil
}

type entityWriter func(textproto.MIMEHeader) (io.Writer, error)

type inlineMIME struct {
	info  string
	parts int
}

func (f *inlineMIME) write(open entityWriter, original textproto.MIMEHeader, raw io.Reader, display bool, depth int) (bool, error) {
	f.parts++
	if f.parts > maxMIMEParts || depth > maxMIMEDepth {
		return false, errInlineMIME
	}
	header, mediaType, params, attachment, err := entityHeaders(original)
	if err != nil {
		return false, err
	}
	display = display && !attachment
	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding")))
	if display {
		switch mediaType {
		case "multipart/mixed", "multipart/alternative", "multipart/related":
			if encoding != "" && encoding != "7bit" && encoding != "8bit" && encoding != "binary" {
				return false, errInlineMIME
			}
			header.Del("Content-Transfer-Encoding")
			w, err := open(header)
			if err != nil {
				return false, err
			}
			return f.writeMultipart(w, raw, mediaType, params, depth)
		case "text/plain", "text/html":
			decoded, err := decodeTransfer(encoding, raw)
			if err != nil {
				return false, err
			}
			decoded, err = readCharset(params["charset"], decoded)
			if err != nil {
				return false, err
			}
			body, err := io.ReadAll(io.LimitReader(decoded, maxInlineText+1))
			if err != nil || len(body) > maxInlineText || !utf8.Valid(body) {
				return false, errInlineMIME
			}
			params["charset"] = "utf-8"
			header.Set("Content-Type", mime.FormatMediaType(mediaType, params))
			header.Set("Content-Transfer-Encoding", "base64")
			w, err := open(header)
			if err != nil {
				return false, err
			}
			if mediaType == "text/html" {
				return true, writeBase64Lines(w, bytes.NewReader(prependHTML(body, f.info)))
			}
			return true, writeBase64Lines(w, io.MultiReader(strings.NewReader(f.info), bytes.NewReader(body)))
		}
	}
	// Keep opaque compound attachments as-is; unlike ordinary leaves,
	// multipart and message entities cannot safely be re-encoded wholesale.
	// For a signed/encrypted display body, keep the original mail instead.
	if strings.HasPrefix(mediaType, "multipart/") || strings.HasPrefix(mediaType, "message/") {
		if display {
			return false, errInlineMIME
		}
		w, err := open(header)
		if err != nil {
			return false, err
		}
		return false, copyWireMessage(w, raw)
	}
	decoded, err := decodeTransfer(encoding, raw)
	if err != nil {
		return false, err
	}
	header.Set("Content-Transfer-Encoding", "base64")
	w, err := open(header)
	if err != nil {
		return false, err
	}
	return false, writeBase64Lines(w, decoded)
}

// SMTP DATA canonicalizes bare line endings. Compound attachments that must
// remain untouched can be copied only if their wire representation is safe.
func copyWireMessage(w io.Writer, raw io.Reader) error {
	reader := bufio.NewReaderSize(raw, 1024)
	for {
		line, err := reader.ReadSlice('\n')
		if err != nil && err != io.EOF {
			return errInlineMIME
		}
		content := bytes.TrimSuffix(line, []byte("\r\n"))
		if len(content) > 998 || bytes.IndexFunc(content, func(r rune) bool { return r < 32 && r != '\t' || r > 126 }) >= 0 {
			return errInlineMIME
		}
		if _, writeErr := w.Write(line); writeErr != nil {
			return writeErr
		}
		if err == io.EOF {
			return nil
		}
	}
}

func (f *inlineMIME) writeMultipart(w io.Writer, raw io.Reader, mediaType string, params map[string]string, depth int) (bool, error) {
	boundary := params["boundary"]
	writer := multipart.NewWriter(w)
	if err := writer.SetBoundary(boundary); err != nil {
		return false, errInlineMIME
	}
	reader := multipart.NewReader(raw, boundary)
	shown := false
	first := true
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, errInlineMIME
		}
		display := !shown || mediaType == "multipart/alternative"
		if mediaType == "multipart/related" {
			start := strings.Trim(params["start"], "<>")
			display = start == "" && first || start != "" && start == strings.Trim(part.Header.Get("Content-ID"), "<>")
		}
		changed, err := f.write(writer.CreatePart, part.Header, part, display, depth+1)
		if err != nil {
			return false, err
		}
		shown = shown || changed
		first = false
	}
	if first {
		return false, errInlineMIME
	}
	return shown, writer.Close()
}

func writeForwardHeaders(w io.Writer, cfg Config, subject, deliveryID string, now time.Time, header textproto.MIMEHeader) (io.Writer, error) {
	if _, err := fmt.Fprintf(w, "From: <%s>\r\nTo: <%s>\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: %s\r\nMIME-Version: 1.0\r\n",
		cfg.Email, cfg.Destination, subject, now.UTC().Format(time.RFC1123Z), messageID(deliveryID)); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(header)) {
		for _, value := range header[name] {
			if _, err := fmt.Fprintf(w, "%s: %s\r\n", name, value); err != nil {
				return nil, err
			}
		}
	}
	_, err := io.WriteString(w, "\r\n")
	return w, err
}

// The original MIME is only attached when it cannot be represented inline
// without loss, including unparseable and signed/encrypted messages.
func writeEMLFallback(w io.Writer, cfg Config, raw []byte, subject, deliveryID, info string, now time.Time) error {
	body := multipart.NewWriter(w)
	_, err := writeForwardHeaders(w, cfg, subject, deliveryID, now, textproto.MIMEHeader{
		"Content-Type": {mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": body.Boundary()})},
	})
	if err != nil {
		return err
	}
	part, err := body.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"text/plain; charset=utf-8"},
		"Content-Transfer-Encoding": {"base64"},
	})
	if err != nil {
		return err
	}
	if err := writeBase64Lines(part, strings.NewReader(info+"The original email is attached as original.eml because its MIME format cannot be safely forwarded inline.\r\n")); err != nil {
		return err
	}
	attachment, err := body.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"application/octet-stream; name=original.eml"},
		"Content-Disposition":       {"attachment; filename=original.eml"},
		"Content-Transfer-Encoding": {"base64"},
	})
	if err != nil {
		return err
	}
	if err := writeBase64Lines(attachment, bytes.NewReader(raw)); err != nil {
		return err
	}
	return body.Close()
}

// writeForward creates a new message from the authenticated sender with a
// visible forwarding block and the original MIME body and attachments.
func writeForward(w io.Writer, cfg Config, raw []byte, deliveryID string, now time.Time) error {
	if !validAddress(cfg.Email) || !validAddress(cfg.Destination) || strings.TrimSpace(deliveryID) == "" {
		return errors.New("invalid forwarding envelope or delivery identifier")
	}
	subject := forwardSubject(raw)
	message, err := readForwardMessage(raw)
	var info string
	if err == nil {
		info = forwardedInfo(message.Header)
		// Validate the complete MIME first; if it cannot be inlined, emit
		// the lossless fallback before sending any partial MIME to SMTP.
		compose := func(w io.Writer) (bool, error) {
			msg, err := readForwardMessage(raw)
			if err != nil {
				return false, err
			}
			f := inlineMIME{info: info}
			return f.write(func(header textproto.MIMEHeader) (io.Writer, error) {
				return writeForwardHeaders(w, cfg, subject, deliveryID, now, header)
			}, textproto.MIMEHeader(msg.Header), msg.Body, true, 0)
		}
		if shown, err := compose(io.Discard); err == nil && shown {
			_, err := compose(w)
			return err
		}
	}
	return writeEMLFallback(w, cfg, raw, subject, deliveryID, info, now)
}
