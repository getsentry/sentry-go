package sentry

import (
	"compress/gzip"
	"io"
	"net/http"
	"testing"

	"github.com/getsentry/sentry-go/internal/testutils"
)

var assertEqual = testutils.AssertEqual
var assertNotEqual = testutils.AssertNotEqual
var assertBaggageStringsEqual = testutils.AssertBaggageStringsEqual

// readRequestBody returns r's body, decompressed if it is gzip-encoded.
func readRequestBody(t *testing.T, r *http.Request) []byte {
	t.Helper()
	body := r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return nil
		}
		body = zr
	}
	b, err := io.ReadAll(body)
	if err != nil {
		t.Error(err)
	}
	return b
}
