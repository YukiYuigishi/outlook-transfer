package mailio

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/japanese"
)

func forwarded(t *testing.T, raw []byte) (*mail.Message, []byte) {
	t.Helper()
	var out bytes.Buffer
	err := writeForward(&out, Config{Email: "source@example.test", Destination: "destination@example.test"}, raw, "delivery-1", time.Now())
	require.NoError(t, err)
	wire := out.Bytes()
	for _, line := range bytes.Split(wire, []byte("\r\n")) {
		require.LessOrEqual(t, len(line), 998)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(wire))
	require.NoError(t, err)
	require.Equal(t, "<source@example.test>", msg.Header.Get("From"))
	require.Equal(t, "<destination@example.test>", msg.Header.Get("To"))
	require.Equal(t, messageID("delivery-1"), msg.Header.Get("Message-ID"))
	require.Empty(t, msg.Header.Get("Bcc"))
	return msg, wire
}

func readBase64(t *testing.T, content io.Reader) []byte {
	t.Helper()
	data, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, content))
	require.NoError(t, err)
	return data
}

func mimeReader(t *testing.T, contentType, wantType string, body io.Reader) *multipart.Reader {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(contentType)
	require.NoError(t, err)
	require.Equal(t, wantType, mediaType)
	return multipart.NewReader(body, params["boundary"])
}

func nextPart(t *testing.T, reader *multipart.Reader) *multipart.Part {
	t.Helper()
	part, err := reader.NextRawPart()
	require.NoError(t, err)
	return part
}

func requireEnd(t *testing.T, reader *multipart.Reader) {
	t.Helper()
	_, err := reader.NextRawPart()
	require.ErrorIs(t, err, io.EOF)
}

func TestForwardPlainText(t *testing.T) {
	raw := []byte("From: sender@example.test\r\nDate: Thu, 10 Dec 2026 12:34:56 +0000\r\n" +
		"Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte("日本語\r\nBcc: injected@example.test")) + "?=\r\n" +
		"To: original@example.test\r\nCc: copy@example.test\r\nBcc: private@example.test\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\noriginal =E6=9C=AC=E6=96=87\r\n")
	msg, _ := forwarded(t, raw)
	require.Equal(t, "text/plain; charset=utf-8", msg.Header.Get("Content-Type"))
	require.Equal(t, "base64", msg.Header.Get("Content-Transfer-Encoding"))
	subject, err := (&mime.WordDecoder{}).DecodeHeader(msg.Header.Get("Subject"))
	require.NoError(t, err)
	require.Equal(t, "Fwd: 日本語 Bcc: injected@example.test", subject)
	require.Equal(t, "---------- Forwarded message ---------\r\nFrom: sender@example.test\r\n"+
		"Date: Thu, 10 Dec 2026 12:34:56 +0000\r\nSubject: 日本語 Bcc: injected@example.test\r\n"+
		"To: original@example.test\r\nCc: copy@example.test\r\n\r\noriginal 本文\r\n", string(readBase64(t, msg.Body)))
}

func TestForwardHTML(t *testing.T) {
	raw := []byte("From: sender@example.test\r\nSubject: <hello & world>\r\nTo: recipient@example.test\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n<html><head><title>original</title></head><body title=\"x>y\"><p>HTML body</p></body></html>")
	msg, _ := forwarded(t, raw)
	require.Equal(t, "text/html; charset=utf-8", msg.Header.Get("Content-Type"))
	body := string(readBase64(t, msg.Body))
	require.Contains(t, body, `<body title="x>y"><div>---------- Forwarded message ---------`)
	require.Contains(t, body, `Subject: &lt;hello &amp; world&gt;`)
	require.Contains(t, body, "</div><br>\r\n<p>HTML body</p></body></html>")
}

func TestForwardLegacyCharset(t *testing.T) {
	encoded, err := japanese.ISO2022JP.NewEncoder().Bytes([]byte("日本語の本文"))
	require.NoError(t, err)
	raw := []byte("From: sender@example.test\r\nSubject: =?ISO-2022-JP?B?" + base64.StdEncoding.EncodeToString(encoded) + "?=\r\n" +
		"Content-Type: text/plain; charset=ISO-2022-JP\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString(encoded))
	msg, _ := forwarded(t, raw)
	require.Equal(t, "text/plain; charset=utf-8", msg.Header.Get("Content-Type"))
	subject, err := (&mime.WordDecoder{}).DecodeHeader(msg.Header.Get("Subject"))
	require.NoError(t, err)
	require.Equal(t, "Fwd: 日本語の本文", subject)
	require.Contains(t, string(readBase64(t, msg.Body)), "Subject: 日本語の本文\r\n\r\n日本語の本文")
}

func TestForwardMultipartBodyAndAttachments(t *testing.T) {
	binary := []byte{0, 1, 0xff, '\r', '\n', '.', 0x80}
	encoded := base64.StdEncoding.EncodeToString(binary)
	attachedMail := "From: attachment@example.test\r\nSubject: attached\r\n\r\nAttached body"
	raw := []byte(strings.Join([]string{
		"From: sender@example.test", "Subject: with attachments", "MIME-Version: 1.0", "Content-Type: multipart/mixed; boundary=mixed", "",
		"--mixed", "Content-Type: multipart/alternative; boundary=alt", "",
		"--alt", "Content-Type: text/plain; charset=utf-8", "", "plain body",
		"--alt", `Content-Type: multipart/related; boundary=rel; start="<root>"`, "",
		"--rel", "Content-Type: image/png", "Content-ID: <logo>", "Content-Disposition: inline", "Content-Transfer-Encoding: base64", "", encoded,
		"--rel", "Content-Type: text/html; charset=utf-8", "Content-ID: <root>", "", `<p>HTML body<img src="cid:logo"></p>`,
		"--rel--", "--alt--",
		"--mixed", "Content-Type: application/octet-stream; name=data.bin", "Content-Disposition: attachment; filename=data.bin", "Content-Transfer-Encoding: binary", "", string(binary),
		"--mixed", "Content-Type: text/plain; charset=utf-8", "Content-Disposition: attachment; filename=notes.txt", "", "not a display body",
		"--mixed", "Content-Type: message/rfc822", "Content-Disposition: attachment; filename=attached.eml", "", attachedMail,
		"--mixed--", "",
	}, "\r\n"))
	msg, _ := forwarded(t, raw)
	mixed := mimeReader(t, msg.Header.Get("Content-Type"), "multipart/mixed", msg.Body)
	alternatives := nextPart(t, mixed)
	alt := mimeReader(t, alternatives.Header.Get("Content-Type"), "multipart/alternative", alternatives)
	plain := nextPart(t, alt)
	require.Contains(t, string(readBase64(t, plain)), "Subject: with attachments\r\n\r\nplain body")
	images := nextPart(t, alt)
	related := mimeReader(t, images.Header.Get("Content-Type"), "multipart/related", images)
	logo := nextPart(t, related)
	require.Equal(t, "<logo>", logo.Header.Get("Content-ID"))
	require.Equal(t, binary, readBase64(t, logo))
	markup := nextPart(t, related)
	require.Equal(t, "<root>", markup.Header.Get("Content-ID"))
	body := string(readBase64(t, markup))
	require.Contains(t, body, "Forwarded message")
	require.Contains(t, body, `<p>HTML body<img src="cid:logo"></p>`)
	requireEnd(t, related)
	requireEnd(t, alt)
	attachment := nextPart(t, mixed)
	require.Equal(t, "data.bin", attachment.FileName())
	require.Equal(t, binary, readBase64(t, attachment))
	notes := nextPart(t, mixed)
	require.Equal(t, "notes.txt", notes.FileName())
	require.Equal(t, "not a display body", string(readBase64(t, notes)))
	mailAttachment := nextPart(t, mixed)
	require.Equal(t, "attached.eml", mailAttachment.FileName())
	mailBody, err := io.ReadAll(mailAttachment)
	require.NoError(t, err)
	require.Equal(t, attachedMail, string(mailBody))
	requireEnd(t, mixed)
}

func TestForwardPreservingFallback(t *testing.T) {
	for name, raw := range map[string]string{
		"malformed multipart after body": "Subject: example\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nbody\r\n--x\r\ninvalid header\r\n\r\nattachment\r\n--x--\r\n",
		"unsupported charset":            "Subject: example\r\nContent-Type: text/plain; charset=x-unrecognized\r\n\r\nbody",
		"signed":                         "Subject: example\r\nContent-Type: multipart/signed; boundary=x; protocol=\"application/pgp-signature\"\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nsigned text\r\n--x\r\nContent-Type: application/pgp-signature\r\n\r\nsignature\r\n--x--\r\n",
		"encrypted":                      "Subject: example\r\nContent-Type: application/pkcs7-mime\r\n\r\nencrypted",
		"invalid base64":                 "Subject: example\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\ninvalid!",
	} {
		t.Run(name, func(t *testing.T) {
			msg, wire := forwarded(t, []byte(raw))
			// No fragment of the unsuccessful inline composition precedes fallback.
			require.Equal(t, 1, bytes.Count(wire, []byte("\r\nMIME-Version: 1.0\r\n")))
			parts := mimeReader(t, msg.Header.Get("Content-Type"), "multipart/mixed", msg.Body)
			text := nextPart(t, parts)
			require.Contains(t, string(readBase64(t, text)), "cannot be safely forwarded inline")
			original := nextPart(t, parts)
			require.Equal(t, "original.eml", original.FileName())
			require.Equal(t, raw, string(readBase64(t, original)))
			requireEnd(t, parts)
		})
	}
}
