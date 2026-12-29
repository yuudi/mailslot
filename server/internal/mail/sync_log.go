package mail

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type syncProgress struct {
	logger           *slog.Logger
	initial          bool
	stage, operation string
	started, updated time.Time
}

func (p *syncProgress) enter(stage string, fields ...any) {
	if p == nil {
		return
	}
	p.stage = stage
	p.operation = ""
	p.updated = time.Now()
	if p.initial {
		p.logger.With("phase", stage).Info("mailbox initial sync phase", fields...)
	}
}

// Record the current operation for failures without logging every message.
func (p *syncProgress) step(operation string) {
	if p != nil {
		p.operation = operation
	}
}

func (p *syncProgress) report(counter string, count int) {
	if p != nil && p.initial && time.Since(p.updated) >= 30*time.Second {
		p.logger.Info("mailbox initial sync progress", "phase", p.stage, counter, count)
		p.updated = time.Now()
	}
}

func (p *syncProgress) finish(err error) {
	elapsed := time.Since(p.started).Milliseconds()
	if err == nil {
		if p.initial {
			p.logger.Info("mailbox initial sync completed", "elapsed_ms", elapsed)
		}
		return
	}

	// Provider and database errors can embed URLs, tokens or message data.
	// Emit only static reason codes and numeric status codes.
	var status statusError
	var dbErr *sqlite.Error
	var tokenFailure *oauth2.RetrieveError
	var network net.Error
	var imapErr *imap.Error
	fields := []any{"phase", p.stage, "elapsed_ms", elapsed}
	if p.operation != "" {
		fields = append(fields, "operation", p.operation)
	}
	switch {
	case errors.Is(err, oauthAccountDiffers):
		fields = append(fields, "reason", "account_mismatch")
	case errors.Is(err, errPending):
		return
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, context.DeadlineExceeded):
		fields = append(fields, "reason", "timeout")
	case errors.Is(err, model.ErrStale):
		fields = append(fields, "reason", "mailbox_changed")
	case errors.As(err, &dbErr):
		fields = append(fields, "reason", "sqlite", "sqlite_code", dbErr.Code())
		if dbErr.Code() == sqlite3.SQLITE_IOERR_GETTEMPPATH {
			fields = append(fields, "sqlite_detail", "no_temp_directory")
		}
	case errors.As(err, &tokenFailure):
		fields = append(fields, "reason", "oauth_token")
		if tokenFailure.Response != nil {
			fields = append(fields, "http_status", tokenFailure.Response.StatusCode)
		}
	case errors.As(err, &status):
		fields = append(fields, "reason", "provider_http", "http_status", int(status))
	case errors.Is(err, errGmailLabels):
		fields = append(fields, "reason", "gmail_invalid_labels")
	case errors.Is(err, errGmailMessageID):
		fields = append(fields, "reason", "gmail_invalid_message_id")
	case errors.Is(err, errUIDValidity):
		fields = append(fields, "reason", "imap_uidvalidity_changed")
	case errors.As(err, &imapErr):
		fields = append(fields, "reason", "imap_rejected")
	case errors.Is(err, errScan):
		fields = append(fields, "reason", "incomplete_scan")
	case errors.As(err, &network), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		fields = append(fields, "reason", "network")
	case strings.HasPrefix(p.operation, "imap_"), strings.HasPrefix(p.stage, "imap_"):
		fields = append(fields, "reason", "imap_command_failed")
	default:
		fields = append(fields, "reason", "unexpected_error")
	}
	p.logger.Warn("mailbox sync failed", fields...)
}
