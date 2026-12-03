// Documentation examples for Metrics page.
//
// Run with: go run ./examples/docs_metrics
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	ctx := context.Background()
	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	// ANCHOR: metrics
	now := time.Now()
	thirtyDaysAgo := now.Add(-30 * 24 * time.Hour)
	sixHoursAgo := now.Add(-6 * time.Hour)
	hourAgo := now.Add(-time.Hour)

	// Account-level: active basins over the last 30 days
	accountMetrics, _ := client.Metrics.Account(ctx, &s2.AccountMetricsArgs{
		Set:   s2.AccountMetricSetActiveBasins,
		Start: &thirtyDaysAgo,
		End:   &now,
	})

	// Basin-level: storage usage with hourly resolution
	hourInterval := s2.TimeseriesIntervalHour
	basinMetrics, _ := client.Metrics.Basin(ctx, &s2.BasinMetricsArgs{
		Basin:    "events",
		Set:      s2.BasinMetricSetStorage,
		Start:    &sixHoursAgo,
		End:      &now,
		Interval: &hourInterval,
	})

	// Stream-level: storage for a specific stream
	minuteInterval := s2.TimeseriesIntervalMinute
	streamMetrics, _ := client.Metrics.Stream(ctx, &s2.StreamMetricsArgs{
		Basin:    "events",
		Stream:   "user-actions",
		Set:      s2.StreamMetricSetStorage,
		Start:    &hourAgo,
		End:      &now,
		Interval: &minuteInterval,
	})
	// ANCHOR_END: metrics

	fmt.Println(accountMetrics, basinMetrics, streamMetrics)
}
