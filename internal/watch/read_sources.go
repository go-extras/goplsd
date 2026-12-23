package watch

import (
	"context"
	"errors"
	"runtime"
	"sync"
)

// ReadSources reads saved files of an observed checkout as ReadSelectedSource
// does, but opens the read roots only once for each worker. It calls visit from
// several goroutines, and skips a file that is larger than maxBytes, that cannot
// be read or that has changed since the observation. After a cancellation it
// starts no further reads.
func ReadSources(ctx context.Context, options Options, snapshot Snapshot, paths []string, maxBytes int64, visit func(path string, data []byte)) error {
	workers := min(max(1, runtime.GOMAXPROCS(0)/2), 8, 1+len(paths)/64)
	next := make(chan string)
	errs := make([]error, workers)
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			reader, err := openSelectedSources(ctx, options, snapshot)
			for path := range next {
				if err != nil || ctx.Err() != nil {
					continue
				}
				if data, readErr := savedGoSource(ctx, snapshot, reader, path, min(maxBytes, options.MaxBytes)); readErr == nil {
					visit(path, data)
				}
			}
			if err == nil {
				err = reader.close()
			}
			errs[worker] = err
		})
	}
	for _, path := range paths {
		select {
		case next <- path:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(next)
	group.Wait()
	return errors.Join(append(errs, ctx.Err())...)
}
