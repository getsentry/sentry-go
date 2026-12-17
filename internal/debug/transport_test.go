package debug

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestTransportDumpsGzipBodyDecompressed(t *testing.T) {
	const payload = `{"message":"hello"}`
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	wire := compressed.Bytes()

	req, err := http.NewRequest(http.MethodPost, "http://example.com/api/1/envelope/", bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Encoding", "gzip")

	var sent []byte
	var out bytes.Buffer
	transport := &Transport{
		RoundTripper: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
		}),
		Output: &out,
		Dump:   true,
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if !strings.Contains(out.String(), payload) {
		t.Errorf("dump does not contain the decompressed body:\n%s", out.String())
	}
	if !bytes.Equal(sent, wire) {
		t.Error("request body sent upstream was changed")
	}
}
