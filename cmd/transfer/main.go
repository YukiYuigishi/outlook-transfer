package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yukiyuigishi/outlook-transfer/internal/auth"
	"github.com/yukiyuigishi/outlook-transfer/internal/config"
	"github.com/yukiyuigishi/outlook-transfer/internal/mailio"
	"github.com/yukiyuigishi/outlook-transfer/internal/service"
)

const usage = `outlook-transfer — forward mail from an authorized Microsoft account

Usage:
  transfer login    Sign in interactively and save the OAuth token
  transfer serve    Run the persistent forwarding queue (default)
  transfer status   Show the persisted mail transfer status as JSON
  transfer --help   Show this help

Configuration is read from the environment and an optional .env file.
CLIENT_ID, FORWARD_FROM_EMAIL, and FORWARD_TO_EMAIL select the account and recipient.
INITIAL_SYNC=new (default) starts with new mail only; INITIAL_SYNC=all explicitly includes existing mail.
`

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, logger)
	stop()
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("transfer failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer, logger *slog.Logger) error {
	command := "serve"
	if len(args) > 0 {
		command = args[0]
	}
	if len(args) > 1 {
		return errors.New("unexpected arguments; use transfer --help")
	}
	switch command {
	case "help", "-h", "--help":
		_, err := io.WriteString(out, usage)
		return err
	case "login", "serve", "status":
	default:
		return errors.New("unknown command; use transfer --help")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if command == "status" {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		status, err := service.ReadStatus(ctx, cfg.DBPath)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(status)
	}

	credentials := auth.Config{
		ClientID:    cfg.ClientID,
		Email:       cfg.SourceEmail,
		Tenant:      cfg.Tenant,
		RedirectURI: cfg.RedirectURI,
		TokenFile:   cfg.TokenFile,
	}
	if command == "login" {
		if err := cfg.ValidateLogin(); err != nil {
			return err
		}
		return auth.Login(ctx, credentials, out)
	}
	if err := cfg.ValidateServe(); err != nil {
		return err
	}
	return serve(ctx, cfg, credentials, logger)
}

func serve(ctx context.Context, cfg config.Config, credentials auth.Config, logger *slog.Logger) (err error) {
	tokens, err := auth.Open(credentials)
	if err != nil {
		return err
	}
	mail, err := mailio.New(mailio.Config{
		Email:           cfg.SourceEmail,
		Destination:     cfg.DestinationEmail,
		IMAPAddr:        cfg.IMAPAddr,
		SMTPAddr:        cfg.SMTPAddr,
		MaxMessageBytes: cfg.MaxMessageBytes,
		Timeout:         cfg.IOTimeout,
	}, tokens)
	if err != nil {
		return err
	}
	svc, err := service.Open(ctx, service.Config{
		DBPath:           cfg.DBPath,
		SourceEmail:      cfg.SourceEmail,
		DestinationEmail: cfg.DestinationEmail,
		Mailbox:          cfg.Mailbox,
		PollInterval:     cfg.PollInterval,
		BatchSize:        cfg.BatchSize,
		OnlyNew:          cfg.OnlyNew,
		JobTimeout:       cfg.JobTimeout,
	}, mail, logger)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, svc.Close()) }()
	logger.InfoContext(ctx, "forwarding service started")
	return svc.Run(ctx)
}
