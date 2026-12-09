package mailio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScanWindow(t *testing.T) {
	for _, tt := range []struct {
		name          string
		cursor        Cursor
		validity      uint32
		next          uint32
		limit         uint32
		onlyNew       bool
		start, last   uint32
		more, wantErr bool
	}{
		{name: "first all", validity: 12, next: 100, limit: 10, start: 1, last: 10, more: true},
		{name: "first new", validity: 12, next: 100, limit: 10, onlyNew: true, last: 99},
		{name: "new messages", cursor: Cursor{12, 99}, validity: 12, next: 104, limit: 10, onlyNew: true, start: 100, last: 103},
		{name: "no new mail", cursor: Cursor{12, 99}, validity: 12, next: 100, limit: 10, last: 99},
		{name: "empty mailbox", validity: 12, next: 1, limit: 10},
		{name: "validity change", cursor: Cursor{11, 99}, validity: 12, next: 5, limit: 10, onlyNew: true, start: 1, last: 4},
		{name: "upper boundary", cursor: Cursor{12, math.MaxUint32 - 3}, validity: 12, next: math.MaxUint32, limit: 100, start: math.MaxUint32 - 2, last: math.MaxUint32 - 1},
		{name: "invalid validity", next: 100, limit: 10, wantErr: true},
		{name: "invalid next", validity: 12, limit: 10, wantErr: true},
		{name: "invalid limit", validity: 12, next: 100, wantErr: true},
		{name: "overflow limit", validity: 12, next: 100, limit: maxScanLimit + 1, wantErr: true},
		{name: "regressed next", cursor: Cursor{12, 99}, validity: 12, next: 99, limit: 10, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, start, err := scanWindow(tt.cursor, tt.validity, tt.next, tt.limit, tt.onlyNew)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if start != tt.start || got.LastUID != tt.last || got.UIDValidity != tt.validity || got.More != tt.more {
				t.Fatalf("unexpected scan window: start=%d, result=%+v", start, got)
			}
		})
	}
}

// A scripted in-memory IMAP connection checks the exact wire commands without
// connecting to an account or listening on a network port.
func scriptedSession(t *testing.T, run func(*bufio.Reader, io.Writer) error) *imapSession {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	stop := context.AfterFunc(ctx, func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	result := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		result <- run(bufio.NewReader(serverConn), serverConn)
	}()
	session := newIMAPSession(clientConn, func() { _ = clientConn.Close() })
	t.Cleanup(func() {
		session.close()
		stop()
		cancel()
		_ = serverConn.Close()
		select {
		case err := <-result:
			if err != nil {
				t.Errorf("scripted IMAP session: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("scripted IMAP session did not stop")
		}
	})
	return session
}

func expectCommand(r *bufio.Reader, expected string) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	tag, command, ok := strings.Cut(strings.TrimSpace(line), " ")
	if !ok || command != expected {
		return "", fmt.Errorf("expected command %q, got %q", expected, command)
	}
	return tag, nil
}

func expectExamine(r *bufio.Reader, w io.Writer) error {
	tag, err := expectCommand(r, "EXAMINE \"INBOX\"")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "* FLAGS (\\Seen)\r\n* 3 EXISTS\r\n* OK [UIDVALIDITY 7] valid\r\n* OK [UIDNEXT 15] next\r\n%s OK [READ-ONLY] examined\r\n", tag)
	return err
}

func TestMailboxEncoding(t *testing.T) {
	if got := quoteMailbox("A&B \"folder\" 日本語"); got != "\"A&-B \\\"folder\\\" &ZeVnLIqe-\"" {
		t.Fatalf("wrong modified UTF-7 quoting: %s", got)
	}
}

func TestAuthenticateWire(t *testing.T) {
	const user = "source@example.test"
	const token = "fake-token"
	payload := base64.StdEncoding.EncodeToString([]byte("user=" + user + "\x01auth=Bearer " + token + "\x01\x01"))
	for _, initial := range []bool{false, true} {
		t.Run(fmt.Sprint("SASL-IR=", initial), func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				greeting := "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2"
				if initial {
					greeting += " SASL-IR"
				}
				if _, err := io.WriteString(w, greeting+"] ready\r\n"); err != nil {
					return err
				}
				authCommand := "AUTHENTICATE XOAUTH2"
				if initial {
					authCommand += " " + payload
				}
				tag, err := expectCommand(r, authCommand)
				if err != nil {
					return err
				}
				if !initial {
					if _, err := io.WriteString(w, "+ \r\n"); err != nil {
						return err
					}
					reply, err := r.ReadString('\n')
					if err != nil || reply != payload+"\r\n" {
						return errors.New("wrong initial XOAUTH2 response")
					}
				}
				_, err = fmt.Fprintf(w, "%s OK authenticated\r\n", tag)
				return err
			})
			if err := s.authenticate(user, token); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAuthenticationRejection(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		if _, err := io.WriteString(w, "* OK [CAPABILITY IMAP4rev1] ready\r\n"); err != nil {
			return err
		}
		tag, err := expectCommand(r, "AUTHENTICATE XOAUTH2")
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, "+ \r\n"); err != nil {
			return err
		}
		if _, err := r.ReadString('\n'); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "+ private-synthetic-rejection\r\n"); err != nil {
			return err
		}
		line, err := r.ReadString('\n')
		if err != nil || line != "\r\n" {
			return errors.New("expected empty challenge response")
		}
		_, err = fmt.Fprintf(w, "%s NO private-synthetic-rejection\r\n", tag)
		return err
	})
	err := s.authenticate("source@example.test", "fake-token")
	if err == nil || strings.Contains(err.Error(), "private-synthetic-rejection") {
		t.Fatalf("authentication result was not rejected safely: %v", err)
	}
}

func TestDiscoverWire(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		if err := expectExamine(r, w); err != nil {
			return err
		}
		tag, err := expectCommand(r, "UID SEARCH UID 11:14")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "* 2 FETCH (FLAGS (\\Seen))\r\n* SEARCH 12\r\n* 4 EXISTS\r\n* SEARCH 14 12\r\n%s OK searched\r\n", tag)
		return err
	})
	data, err := s.examine("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.discover(data, Cursor{7, 10}, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.UIDValidity != 7 || got.LastUID != 14 || got.More || !slices.Equal(got.UIDs, []uint32{12, 14}) {
		t.Fatalf("unexpected discovery result: %+v", got)
	}
}

func TestDiscoverResponses(t *testing.T) {
	for _, tt := range []struct {
		name, response string
		wantOK         bool
	}{
		{"empty", "* SEARCH\r\n", true},
		{"no search response", "* 3 EXISTS\r\n", false},
		{"UID before window", "* SEARCH 9\r\n", false},
		{"UID above window", "* SEARCH 15\r\n", false},
		{"UID overflow", "* SEARCH 4294967296\r\n", false},
		{"invalid UID", "* SEARCH +12\r\n", false},
		{"unknown extension", "* ESEARCH UID COUNT 0\r\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				tag, err := expectCommand(r, "UID SEARCH UID 11:14")
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(w, "%s%s OK searched\r\n", tt.response, tag)
				return err
			})
			got, err := s.discover(mailboxInfo{7, 15}, Cursor{7, 10}, 10, false)
			if tt.wantOK {
				if err != nil || got.LastUID != 14 || len(got.UIDs) != 0 {
					t.Fatalf("empty range did not advance correctly: %+v, %v", got, err)
				}
			} else if err == nil || got.LastUID != 0 {
				t.Fatalf("accepted unexpected search response: %+v, %v", got, err)
			}
		})
	}
}

func TestExamineRejectsReadWrite(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		tag, err := expectCommand(r, "EXAMINE \"INBOX\"")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "* OK [UIDVALIDITY 7] valid\r\n* OK [UIDNEXT 15] next\r\n%s OK [READ-WRITE] selected\r\n", tag)
		return err
	})
	if _, err := s.examine("INBOX"); err == nil {
		t.Fatal("accepted a read-write mailbox")
	}
}

func TestFetchWire(t *testing.T) {
	raw := []byte("From: sender@example.test\r\nSubject: Sample\r\n\r\n* OK [UIDVALIDITY 500] synthetic body\r\n) \x00\xfe\r\n")
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprint("UID-after-literal=", after), func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				if err := expectExamine(r, w); err != nil {
					return err
				}
				tag, err := expectCommand(r, "UID FETCH 12 (UID RFC822.SIZE)")
				if err != nil {
					return err
				}
				if _, err := fmt.Fprintf(w, "* 2 FETCH (UID 13 FLAGS (\\Seen))\r\n* 1 FETCH (RFC822.SIZE %d UID 12)\r\n%s OK size\r\n", len(raw), tag); err != nil {
					return err
				}
				tag, err = expectCommand(r, "UID FETCH 12 (UID BODY.PEEK[])")
				if err != nil {
					return err
				}
				before, suffix := "UID 12 ", ""
				if after {
					before, suffix = "", " UID 12"
				}
				_, err = fmt.Fprintf(w, "* 2 FETCH (FLAGS ())\r\n* 1 FETCH (%sBODY[] {%d}\r\n%s%s FLAGS (\\Seen))\r\n* 3 EXISTS\r\n%s OK fetched\r\n", before, len(raw), raw, suffix, tag)
				return err
			})
			if _, err := s.examine("INBOX"); err != nil {
				t.Fatal(err)
			}
			size, err := s.fetchSize(12)
			if err != nil || size != int64(len(raw)) {
				t.Fatalf("size=%d, err=%v", size, err)
			}
			body, err := s.fetchBody(12, 1024)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(body, raw) {
				t.Fatal("raw synthetic contents changed during fetch")
			}
		})
	}
}

func TestFetchEstimatedSize(t *testing.T) {
	// Use the size discrepancy observed in the field with synthetic content.
	const privateBody = "synthetic-private-body"
	raw := bytes.Repeat([]byte(privateBody+"\r\n"), 620)
	raw = append(raw[:14234], '\r', '\n')
	for _, advertised := range []int64{62462, 3, int64(len(raw))} {
		t.Run(fmt.Sprint(advertised), func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				tag, err := expectCommand(r, "UID FETCH 12 (UID RFC822.SIZE)")
				if err != nil {
					return err
				}
				if _, err := fmt.Fprintf(w, "* 1 FETCH (UID 12 RFC822.SIZE %d)\r\n%s OK size\r\n", advertised, tag); err != nil {
					return err
				}
				tag, err = expectCommand(r, "UID FETCH 12 (UID BODY.PEEK[])")
				if err != nil {
					return err
				}
				// The actual complete literal is below the cap, even if
				// the estimate is larger. UID can follow the literal.
				_, err = fmt.Fprintf(w, "* 1 FETCH (BODY[] {%d}\r\n%s UID 12 RFC822.SIZE %d)\r\n%s OK fetched\r\n", len(raw), raw, advertised, tag)
				return err
			})
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			c, err := New(Config{
				Email: "source@example.test", Destination: "target@example.test",
				IMAPAddr: "imap.example.test:993", SMTPAddr: "smtp.example.test:587",
				MaxMessageBytes: int64(len(raw)),
			}, testTokenProvider{token: "fake-token"}, logger)
			require.NoError(t, err)
			body, err := c.fetchMessage(t.Context(), logger, s, 12)
			require.NoError(t, err)
			require.Equal(t, raw, body)
			require.Contains(t, logs.String(), "IMAP UID size fetch completed")
			require.Contains(t, logs.String(), "IMAP UID body fetch completed")
			require.Contains(t, logs.String(), fmt.Sprintf("\"advertised_bytes\":%d", advertised))
			require.Contains(t, logs.String(), fmt.Sprintf("\"actual_bytes\":%d", len(raw)))
			require.Contains(t, logs.String(), fmt.Sprintf("\"size_matches\":%t", advertised == int64(len(raw))))
			require.NotContains(t, logs.String(), privateBody)
			require.NotContains(t, logs.String(), "source@example.test")
			require.NotContains(t, logs.String(), "target@example.test")
			require.NotContains(t, logs.String(), "fake-token")
		})
	}
}

func TestFetchSizeResponses(t *testing.T) {
	for _, tt := range []struct {
		name, response string
		wantGone       bool
	}{
		{"message missing", "* 2 FETCH (UID 13 FLAGS ())\r\n", true},
		{"UID missing", "* 1 FETCH (RFC822.SIZE 3)\r\n", false},
		{"size missing", "* 1 FETCH (UID 12 FLAGS ())\r\n", false},
		{"wrong UID", "* 1 FETCH (UID 13 RFC822.SIZE 3)\r\n", false},
		{"malformed size", "* 1 FETCH (UID 12 RFC822.SIZE -1)\r\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				tag, err := expectCommand(r, "UID FETCH 12 (UID RFC822.SIZE)")
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(w, "%s%s OK size\r\n", tt.response, tag)
				return err
			})
			_, err := s.fetchSize(12)
			if err == nil || errors.Is(err, ErrMessageGone) != tt.wantGone {
				t.Fatalf("unexpected missing/invalid UID result: %v", err)
			}
		})
	}
}

func TestMalformedBodyResponses(t *testing.T) {
	for _, tt := range []struct {
		name, response, status string
	}{
		{"missing UID", "* 1 FETCH (BODY[] {3}\r\nabc)\r\n", "OK"},
		{"wrong UID", "* 1 FETCH (BODY[] {3}\r\nabc UID 13)\r\n", "OK"},
		{"duplicate body", "* 1 FETCH (UID 12 BODY[] {3}\r\nabc BODY[] {3}\r\nxyz)\r\n", "OK"},
		{"negative literal", "* 1 FETCH (UID 12 BODY[] {-1}\r\n", "OK"},
		{"plus literal", "* 1 FETCH (UID 12 BODY[] {3+}\r\n", "OK"},
		{"overflow literal", "* 1 FETCH (UID 12 BODY[] {9223372036854775808}\r\n", "OK"},
		{"malformed literal", "* 1 FETCH (UID 12 BODY[] {3} tail\r\n", "OK"},
		{"truncated content", "* 1 FETCH (UID 12 BODY[] {3}\r\nab", ""},
		{"literal overrun", "* 1 FETCH (UID 12 BODY[] {2}\r\nabc)\r\n", "OK"},
		{"missing body", "* 1 FETCH (UID 12 FLAGS ())\r\n", "OK"},
		{"nil body", "* 1 FETCH (UID 12 BODY[] NIL)\r\n", "OK"},
		{"partial body", "* 1 FETCH (UID 12 BODY[]<0> {3}\r\nabc)\r\n", "OK"},
		{"invalid suffix", "* 1 FETCH (BODY[] {3}\r\nabcUID 12)\r\n", "OK"},
		{"tagged rejection", "* 1 FETCH (UID 12 BODY[] {3}\r\nabc)\r\n", "NO"},
		{"unrelated tag", "* 1 FETCH (UID 12 BODY[] {3}\r\nabc)\r\nB00001 OK unexpected\r\n", ""},
		{"no completion", "* 1 FETCH (UID 12 BODY[] {3}\r\nabc)\r\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				tag, err := expectCommand(r, "UID FETCH 12 (UID BODY.PEEK[])")
				if err != nil {
					return err
				}
				response := tt.response
				if tt.status != "" {
					response += tag + " " + tt.status + " result\r\n"
				}
				_, err = io.WriteString(w, response)
				return err
			})
			raw, err := s.fetchBody(12, 1024)
			if err == nil || raw != nil {
				t.Fatal("malformed body response was accepted")
			}
		})
	}
}

func TestOversizeLiteralAbortsWire(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		tag, err := expectCommand(r, "UID FETCH 12 (UID RFC822.SIZE)")
		if err != nil {
			return err
		}
		// An underestimate must never allow reading an oversized literal.
		if _, err := fmt.Fprintf(w, "* 1 FETCH (UID 12 RFC822.SIZE 42)\r\n%s OK size\r\n", tag); err != nil {
			return err
		}
		if _, err := expectCommand(r, "UID FETCH 12 (UID BODY.PEEK[])"); err != nil {
			return err
		}
		// Advertise the literal without sending its contents. The client
		// must reject before waiting for the oversized body.
		if _, err := io.WriteString(w, "* 1 FETCH (UID 12 BODY[] {4096}\r\n"); err != nil {
			return err
		}
		if _, err := r.ReadByte(); err == nil {
			return errors.New("unexpected command after oversized literal")
		}
		return nil
	})
	logger := slog.New(slog.DiscardHandler)
	c := &Client{cfg: Config{MaxMessageBytes: 1024}, logger: logger}
	start := time.Now()
	if _, err := c.fetchMessage(t.Context(), logger, s, 12); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("expected oversized message rejection, got %v", err)
	}
	if time.Since(start) >= 4*time.Second {
		t.Fatal("oversize read waited for the literal")
	}
	s.close()
}

func TestValidityChangeDuringFetch(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		if _, err := expectCommand(r, "UID FETCH 12 (UID BODY.PEEK[])"); err != nil {
			return err
		}
		_, err := io.WriteString(w, "* OK [UIDVALIDITY 8] changed\r\n")
		return err
	})
	s.selectedValidity = 7
	if _, err := s.fetchBody(12, 1024); !errors.Is(err, ErrUIDValidityChanged) {
		t.Fatalf("did not detect UID namespace change: %v", err)
	}
}

func TestContextCancellationClosesIMAP(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	stop := context.AfterFunc(ctx, func() { _ = clientConn.Close() })
	defer stop()
	defer cancel()
	s := newIMAPSession(clientConn, func() { _ = clientConn.Close() })
	done := make(chan error, 1)
	go func() {
		_, err := s.fetchBody(12, 1024)
		done <- err
	}()
	if _, err := expectCommand(bufio.NewReader(serverConn), "UID FETCH 12 (UID BODY.PEEK[])"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled IMAP operation succeeded")
		}
		if err := imapError(ctx, "fetch", err); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation was not preserved: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("IMAP did not terminate on cancellation")
	}
}
