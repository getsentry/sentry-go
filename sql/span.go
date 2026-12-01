package sentrysql

import (
	"context"
	"database/sql/driver"
	"errors"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/attribute"
)

const (
	opQuery       = "db.sql.query"
	opExec        = "db.sql.exec"
	opTransaction = "db.sql.transaction"
)

// startQuerySpan creates a child span for a SQL operation only
// when a parent span exists in the passed ctx.
func startQuerySpan(ctx context.Context, conn *sentryConn, cfg *config, op, query string) *sentry.Span {
	description := query
	if cfg != nil {
		description = cfg.obfuscateQuery(query)
	}

	span := startSpan(ctx, cfg, spanParent(ctx, conn), op, description)
	if span != nil {
		span.SetAttributes(attribute.String("db.query.text", description))
	}

	// TODO: add the remaining db span attributes once we have a proper query
	// analyzer for them:
	// - db.operation.name
	// - db.query.summary
	// - db.collection.name
	// - db.query.parameter.<key> behind the PII gate

	return span
}

func startTxSpan(ctx context.Context, cfg *config) *sentry.Span {
	return startSpan(ctx, cfg, sentry.SpanFromContext(ctx), opTransaction, "transaction")
}

func startSpan(ctx context.Context, cfg *config, parent *sentry.Span, op, description string) *sentry.Span {
	if parent == nil {
		return nil
	}

	_, span := sentry.StartSpan(parent.Context(), description,
		sentry.WithOpName(op),
		sentry.WithSpanOrigin(SpanOrigin),
	)
	setSQLData(ctx, span, cfg)
	return span
}

func spanParent(ctx context.Context, conn *sentryConn) *sentry.Span {
	if conn != nil {
		if txSpan := conn.txSpanOrNil(); txSpan != nil {
			return txSpan
		}
	}
	return sentry.SpanFromContext(ctx)
}

func setSQLData(_ context.Context, span *sentry.Span, cfg *config) {
	if span == nil || cfg == nil {
		return
	}
	if cfg.system != "" {
		span.SetAttributes(attribute.String("db.system.name", string(cfg.system)))
	}
	if cfg.driverName != "" {
		span.SetAttributes(attribute.String("db.driver.name", cfg.driverName))
	}
	if cfg.dbName != "" {
		span.SetAttributes(attribute.String("db.namespace", cfg.dbName))
	}
	if cfg.dbUser != "" {
		span.SetAttributes(attribute.String("db.user", cfg.dbUser))
	}
	if cfg.host != "" {
		span.SetAttributes(attribute.String("server.address", cfg.host))
	}
	if cfg.port != 0 {
		span.SetAttributes(attribute.Int("server.port", cfg.port))
	}
	if cfg.socketAddress != "" {
		span.SetAttributes(attribute.String("server.socket.address", cfg.socketAddress))
	}
	if cfg.socketPort != 0 {
		span.SetAttributes(attribute.Int("server.socket.port", cfg.socketPort))
	}
}

func finishSpan(span *sentry.Span, err error) {
	// driver.ErrSkip instructs the driver to fallback to the next available method. In these cases
	// we get two or more spans for the same transaction, so to avoid duplication we don't finish
	// these spans. Currently this works because the spanRecorder skips unfinished spans and doesn't add
	// them to the transactions. We might need a span.Discard in the future if this behavior changes.
	if span == nil || errors.Is(err, driver.ErrSkip) {
		return
	}
	if err != nil {
		span.SetStatus(sentry.SpanStatusInternalError)
	} else {
		span.SetStatus(sentry.SpanStatusOK)
	}
	span.Finish()
}
