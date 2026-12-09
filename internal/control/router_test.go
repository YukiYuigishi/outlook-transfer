package control

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YukiYuigishi/apoke"
	"github.com/yukiyuigishi/outlook-transfer/internal/mailio"
	"github.com/yukiyuigishi/outlook-transfer/internal/service"
)

// This backend is supplied only to initialize the real SQLite/River schema.
// Status requests must never perform any mail operation.
type noMail struct{}

func (noMail) Watch(context.Context, string, func()) error {
	panic("unexpected mailbox watch")
}

func (noMail) Discover(context.Context, string, mailio.Cursor, uint32, bool) (mailio.ScanResult, error) {
	panic("unexpected mailbox scan")
}

func (noMail) Fetch(context.Context, string, mailio.Ref) ([]byte, error) {
	panic("unexpected message fetch")
}

func (noMail) Forward(context.Context, []byte, string) error {
	panic("unexpected SMTP submission")
}

func TestApokeStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transfer.sqlite3")
	svc, err := service.Open(t.Context(), service.Config{
		DBPath: path, SourceEmail: "source@example.test", DestinationEmail: "destination@example.test",
		Mailbox: "INBOX", PollInterval: time.Minute, BatchSize: 200, JobTimeout: time.Minute,
	}, noMail{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	var stdout, stderr bytes.Buffer
	requests := strings.NewReader(`{"method":"GET","path":"/health","expect":{"status":200}}` + "\n" +
		`{"method":"GET","path":"/status","expect":{"status":200}}` + "\n" +
		`{"method":"POST","path":"/status","expect":{"status":405}}` + "\n")
	code := apoke.Execute(t.Context(), func(context.Context) (http.Handler, apoke.Cleanup, error) {
		return NewRouter(func(ctx context.Context) (service.Status, error) {
			return service.ReadStatus(ctx, path)
		}), nil, nil
	}, []string{"batch", "-"}, requests, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("apoke exited %d: %s\n%s", code, stderr.String(), stdout.String())
	}
	decoder := json.NewDecoder(&stdout)
	var health, status, method apoke.Result
	for _, result := range []*apoke.Result{&health, &status, &method} {
		if err := decoder.Decode(result); err != nil || !result.OK {
			t.Fatalf("invalid apoke result: %+v, err=%v", result, err)
		}
	}
	var actual service.Status
	if err := json.Unmarshal(status.Response.Body, &actual); err != nil || actual != (service.Status{}) {
		t.Fatalf("unexpected transfer status: %+v, err=%v", actual, err)
	}
	if strings.Contains(string(status.Response.Body), "example.test") {
		t.Fatal("status disclosed configured email addresses")
	}
}

func TestApokeStatusUnavailable(t *testing.T) {
	var out bytes.Buffer
	code := apoke.Execute(t.Context(), func(context.Context) (http.Handler, apoke.Cleanup, error) {
		return NewRouter(nil), nil, nil
	}, []string{"request", "/status", "--expect-status", "503"}, nil, &out, io.Discard)
	if code != 0 {
		t.Fatalf("apoke returned %d: %s", code, out.String())
	}
}
