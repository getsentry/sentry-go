package sentryzap

import (
	"context"

	"github.com/getsentry/sentry-go"
)

// mockLogEntry implements [sentry.LogEntry] for use in tests.
type mockLogEntry struct {
	Attributes map[string]any
}

func (m *mockLogEntry) StringSlice(key string, value []string) sentry.LogEntry {
	m.Attributes[key] = value
	return m
}

func (m *mockLogEntry) Int64Slice(key string, value []int64) sentry.LogEntry {
	m.Attributes[key] = value
	return m
}

func (m *mockLogEntry) Float64Slice(key string, value []float64) sentry.LogEntry {
	m.Attributes[key] = value
	return m
}

func (m *mockLogEntry) BoolSlice(key string, value []bool) sentry.LogEntry {
	m.Attributes[key] = value
	return m
}

func newMockLogEntry() *mockLogEntry {
	return &mockLogEntry{Attributes: make(map[string]any)}
}

func (m *mockLogEntry) WithCtx(_ context.Context) sentry.LogEntry { return m }
func (m *mockLogEntry) String(key, value string) sentry.LogEntry  { m.Attributes[key] = value; return m }
func (m *mockLogEntry) Int(key string, value int) sentry.LogEntry {
	m.Attributes[key] = int64(value)
	return m
}
func (m *mockLogEntry) Int64(key string, value int64) sentry.LogEntry {
	m.Attributes[key] = value
	return m
}
func (m *mockLogEntry) Float64(key string, value float64) sentry.LogEntry {
	m.Attributes[key] = value
	return m
}
func (m *mockLogEntry) Bool(key string, value bool) sentry.LogEntry {
	m.Attributes[key] = value
	return m
}
func (m *mockLogEntry) Emit(...any)          {}
func (m *mockLogEntry) Emitf(string, ...any) {}
