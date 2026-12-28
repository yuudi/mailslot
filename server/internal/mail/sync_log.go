package mail

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"golang.org/x/oauth2"
)

type syncProgress struct {
	logger           *slog.Logger
	initial          bool
	stage            string
	started, updated time.Time
}

func (p *syncProgress) enter(stage string, fields ...any) {
	if p == nil {
		return
	}
	p.stage = stage
	p.updated = time.Now()
	if p.initial {
		p.logger.With("phase", stage).Info("mailbox initial sync phase", fields...)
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
	// Emit only static reason codes and HTTP status numbers.
	var status statusError
	var tokenFailure *oauth2.RetrieveError
	var network net.Error
	fields := []any{"phase", p.stage, "elapsed_ms", elapsed}
	switch {
	case errors.Is(err, oauthAccountDiffers):
		fields = append(fields, "reason", "account_mismatch")
	case errors.Is(err, errPending):
		return
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, context.DeadlineExceeded):
		fields = append(fields, "reason", "timeout")
	case errors.As(err, &tokenFailure):
		fields = append(fields, "reason", "oauth_token")
		if tokenFailure.Response != nil {
			fields = append(fields, "http_status", tokenFailure.Response.StatusCode)
		}
	case errors.As(err, &status):
		fields = append(fields, "reason", "provider_http", "http_status", int(status))
	case errors.Is(err, errScan):
		fields = append(fields, "reason", "incomplete_scan")
	case errors.As(err, &network):
		fields = append(fields, "reason", "network")
	default:
		fields = append(fields, "reason", "unexpected_error")
	}
	p.logger.Warn("mailbox sync failed", fields...)
}
