package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

// Histogram has fixed millisecond buckets; no client, path, tool or context ID
// ever becomes a metrics label. The last bucket includes the overflow.
type Histogram struct {
	Count       uint64    `json:"count"`
	TotalMillis uint64    `json:"totalMillis"`
	Buckets     [9]uint64 `json:"buckets"`
}
type Metrics struct {
	BucketUpperMillis      [8]int64  `json:"bucketUpperMillis"`
	Requests               Histogram `json:"requests"`
	Initializations        Histogram `json:"initializations"`
	RequestFailures        uint64    `json:"requestFailures"`
	InitializationFailures uint64    `json:"initializationFailures"`
}

type Observer struct {
	mu      sync.Mutex
	metrics Metrics
	logger  *slog.Logger
}

func NewObserver(logger *slog.Logger) *Observer {
	return &Observer{logger: logger, metrics: Metrics{BucketUpperMillis: [8]int64{1, 5, 20, 100, 500, 2000, 10000, 60000}}}
}
func (o *Observer) record(histogram *Histogram, duration time.Duration) {
	millis := max(duration.Milliseconds(), 0)
	histogram.Count++
	histogram.TotalMillis += uint64(millis)
	index := len(o.metrics.BucketUpperMillis)
	for i, bound := range o.metrics.BucketUpperMillis {
		if millis <= bound {
			index = i
			break
		}
	}
	histogram.Buckets[index]++
}
func (o *Observer) Request(requestID, clientID, operation string, metadata manager.Metadata, duration time.Duration, err error) {
	o.mu.Lock()
	o.record(&o.metrics.Requests, duration)
	if err != nil {
		o.metrics.RequestFailures++
	}
	o.mu.Unlock()
	code := "ok"
	if err != nil {
		code = string(failureData(err).Code)
	}
	o.logger.Info("request", "requestId", requestID, "clientId", clientID, "operation", safeOperation(operation), "contextId", metadata.Identity.ContextID, "generation", metadata.Identity.Generation, "backendEpoch", metadata.Identity.BackendEpoch, "sequence", metadata.Sequence, "milliseconds", duration.Milliseconds(), "code", code)
}
func (o *Observer) Snapshot() Metrics { o.mu.Lock(); defer o.mu.Unlock(); return o.metrics }

type observedFactory struct {
	manager.Factory
	observer *Observer
	index    *indexPool
}

func (f *observedFactory) Open(ctx context.Context, spec manager.Spec, generation uint64, subscriptions *watch.Set) (manager.Session, error) {
	start := time.Now()
	session, err := f.Factory.Open(ctx, spec, generation, subscriptions)
	f.recordInitialization(start, err)
	return session, err
}

func (f *observedFactory) OpenIndexed(ctx context.Context, spec manager.Spec, generation uint64, inputs watch.Snapshot) (manager.Session, error) {
	start := time.Now()
	session, err := f.index.open(ctx, spec, generation, inputs)
	f.recordInitialization(start, err)
	return session, err
}

func (f *observedFactory) recordInitialization(start time.Time, err error) {
	f.observer.mu.Lock()
	defer f.observer.mu.Unlock()
	f.observer.record(&f.observer.metrics.Initializations, time.Since(start))
	if err != nil {
		f.observer.metrics.InitializationFailures++
	}
}
func (f *observedFactory) DrainShard(ctx context.Context, key string) error {
	if isIndexedShard(key) {
		return nil
	}
	if drainer, ok := f.Factory.(manager.ShardDrainer); ok {
		return drainer.DrainShard(ctx, key)
	}
	return nil
}
func (f *observedFactory) TryDrainIdleShard(ctx context.Context, key string) (bool, error) {
	if drainer, ok := f.Factory.(manager.IdleShardDrainer); ok {
		return drainer.TryDrainIdleShard(ctx, key)
	}
	if drainer, ok := f.Factory.(manager.ShardDrainer); ok {
		return true, drainer.DrainShard(ctx, key)
	}
	return false, nil
}

func remediation(err error) string {
	code := contract.CodeBackendFailure
	if typed, ok := errors.AsType[*contract.Error](err); ok {
		code = typed.Data().Code
	}
	return contract.Remediation(code)
}
