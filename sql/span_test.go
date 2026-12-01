package sentrysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/sentrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartSpan_NoParentReturnsNil(t *testing.T) {
	t.Parallel()
	span := startQuerySpan(context.Background(), nil, &config{system: SystemPostgreSQL}, opQuery, "SELECT 1")
	assert.Nil(t, span, "startSpan without parent must return nil")
}

var tracing = sentrytest.WithClientOptions(sentry.ClientOptions{TracesSampleRate: new(1.0)})

func TestStartSpan_SpanData(t *testing.T) {
	sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
		ctx, root := sentry.StartSpan(f.NewContext(context.Background()), "root")

		cfg := &config{
			system:        SystemPostgreSQL,
			driverName:    "pgx",
			dbName:        "appdb",
			host:          "db.example.com",
			port:          5432,
			socketAddress: "10.0.0.1",
			socketPort:    5433,
		}
		finishSpan(startQuerySpan(ctx, nil, cfg, opQuery, "SELECT 1"), nil)
		root.Finish()
		f.Flush()

		span := f.Transactions()[0].Spans[0]
		assert.Equal(t, "SELECT ?", span.Description)
		// db.user is absent: user info is not collected.
		assert.Equal(t, map[string]any{
			"db.query.text":         "SELECT ?",
			"db.system.name":        "postgresql",
			"db.driver.name":        "pgx",
			"db.namespace":          "appdb",
			"server.address":        "db.example.com",
			"server.port":           5432.0,
			"server.socket.address": "10.0.0.1",
			"server.socket.port":    5433.0,
		}, span.Data)
	}, tracing)
}

func TestFinishSpan_StatusMapping(t *testing.T) {
	sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
		ctx, root := sentry.StartSpan(f.NewContext(context.Background()), "root")

		okSpan := startQuerySpan(ctx, nil, &config{system: SystemPostgreSQL}, opQuery, "SELECT 1")
		require.NotNil(t, okSpan, "startSpan must return a span when a parent is present")
		finishSpan(okSpan, nil)
		finishSpan(startQuerySpan(ctx, nil, &config{system: SystemPostgreSQL}, opExec, "INSERT INTO t VALUES (1)"), errors.New("boom"))
		root.Finish()
		f.Flush()

		spans := f.Transactions()[0].Spans
		assert.Equal(t, sentry.SpanStatusOK, spans[0].Status)
		assert.Equal(t, sentry.SpanStatusInternalError, spans[1].Status)
	}, tracing)
}

func TestStartQuerySpan_UsesTransactionParent(t *testing.T) {
	sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
		ctx, root := sentry.StartSpan(f.NewContext(context.Background()), "root")

		cfg := &config{system: SystemPostgreSQL}
		conn := &sentryConn{cfg: cfg}
		txSpan := startTxSpan(ctx, cfg)
		require.NotNil(t, txSpan)
		conn.activeTx = newTx(nil, txSpan)

		finishSpan(startQuerySpan(context.Background(), conn, cfg, opQuery, "SELECT 42"), nil)
		root.Finish()
		f.Flush()

		// The transaction span is still open, so the query is the only child sent.
		querySpan := f.Transactions()[0].Spans[0]
		assert.Equal(t, txSpan.SpanID(), querySpan.ParentSpanID)
		assert.Equal(t, "SELECT ?", querySpan.Description)
	}, tracing)
}

type testConn struct{}

func (testConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (testConn) Close() error                        { return nil }
func (testConn) Begin() (driver.Tx, error)           { return testTx{}, nil }

type testTx struct{}

func (testTx) Commit() error   { return nil }
func (testTx) Rollback() error { return nil }

func TestBeginClearsActiveTxSpan(t *testing.T) {
	conn := &sentryConn{conn: testConn{}, cfg: &config{system: SystemPostgreSQL}}
	conn.activeTx = newTx(nil, &sentry.Span{})

	tx, err := conn.Begin()
	require.NoError(t, err)
	assert.Nil(t, conn.txSpanOrNil())

	require.NoError(t, tx.Commit())
	assert.Nil(t, conn.txSpanOrNil())
}

func TestSentryTxFinishClearsConnSpan(t *testing.T) {
	sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
		ctx, root := sentry.StartSpan(f.NewContext(context.Background()), "root")

		cfg := &config{system: SystemPostgreSQL}
		conn := &sentryConn{cfg: cfg}
		span := startTxSpan(ctx, cfg)
		require.NotNil(t, span)

		tx := newTx(nil, span)
		conn.activeTx = tx
		tx.finish(nil, sentry.SpanStatusAborted)

		assert.Nil(t, conn.txSpanOrNil())
		root.Finish()
		f.Flush()
		assert.Equal(t, sentry.SpanStatusAborted, f.Transactions()[0].Spans[0].Status)
	}, tracing)
}
