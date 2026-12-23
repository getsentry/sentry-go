// Command spotlighttest is the test app for the Spotlight job in .github/workflows/test.yml.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/getsentry/sentry-go"
)

func main() {
	rate, err := strconv.ParseFloat(os.Getenv("TEST_SAMPLE_RATE"), 64)
	if err != nil {
		log.Fatal(err)
	}
	rounds, err := strconv.Atoi(os.Getenv("TEST_ROUNDS"))
	if err != nil {
		log.Fatal(err)
	}
	err = sentry.Init(sentry.ClientOptions{
		SampleRate:       &rate,
		TracesSampleRate: &rate,
		Spotlight:        os.Getenv("TEST_SPOTLIGHT"),
	})
	if err != nil {
		log.Fatal(err)
	}

	for round := range rounds {
		if round > 0 {
			time.Sleep(time.Second)
		}
		ctx, span := sentry.StartSpan(context.Background(), "test-span")
		sentry.CaptureError(ctx, fmt.Errorf("test-error %d", round))
		sentry.NewLogger(ctx).Info().Emit("test-log")
		sentry.NewMeter(ctx).Count("test-metric", 1)
		span.Finish()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sentry.Flush(ctx)
}
