// Command spotlighttest is the test app for the Spotlight job in .github/workflows/test.yml.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/getsentry/sentry-go"
	sentryhttpclient "github.com/getsentry/sentry-go/httpclient"
)

func main() {
	options := sentry.ClientOptions{Spotlight: os.Getenv("TEST_SPOTLIGHT")}
	if value, ok := os.LookupEnv("TEST_SAMPLE_RATE"); ok {
		rate, err := strconv.ParseFloat(value, 64)
		if err != nil {
			log.Fatal(err)
		}
		options.SampleRate, options.TracesSampleRate = &rate, &rate
	}
	rounds, err := strconv.Atoi(os.Getenv("TEST_ROUNDS"))
	if err != nil {
		log.Fatal(err)
	}
	if err := sentry.Init(options); err != nil {
		log.Fatal(err)
	}
	client := http.Client{Transport: sentryhttpclient.NewSentryRoundTripper(nil)}

	for round := range rounds {
		if round > 0 {
			time.Sleep(time.Second)
		}
		ctx, span := sentry.StartSpan(context.Background(), "test-span")
		sentry.CaptureError(ctx, fmt.Errorf("test-error %d", round))
		sentry.NewLogger(ctx).Info().Emit("test-log")
		sentry.NewMeter(ctx).Count("test-metric", 1)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, os.Getenv("TEST_REQUEST_URL"), nil) //nolint:gosec // The test harness sets the URL
		if err != nil {
			log.Fatal(err)
		}
		response, err := client.Do(request) //nolint:gosec // The test harness sets the URL
		if err != nil {
			log.Fatal(err)
		}
		response.Body.Close()
		span.Finish()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sentry.Flush(ctx)
}
