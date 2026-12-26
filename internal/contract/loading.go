package contract

import (
	"context"
	"time"
)

type loadReportKey struct{}

// WithLoadReport returns a context for a request that can join a load of an
// earlier one. If it does, report gets the time at which the load began.
func WithLoadReport(ctx context.Context, report func(began time.Time)) context.Context {
	return context.WithValue(ctx, loadReportKey{}, report)
}

// ReportLoad tells the caller of a request when the load that it waits for
// began.
func ReportLoad(ctx context.Context, began time.Time) {
	if report, ok := ctx.Value(loadReportKey{}).(func(time.Time)); ok {
		report(began)
	}
}
