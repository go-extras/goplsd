package service

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
)

const (
	maxFanoutWorkers = 2
	// Keep the full native payload when it fits. Sixteen such results leave
	// capacity for framing and context provenance within the 4 MiB wire cap.
	maxSearchResult = 128 << 10
)

// Search snapshots only explicitly named contexts. Results are observations
// completed under individual disk leases, with no shared workspace snapshot.
func (s *Service) Search(ctx context.Context, params bridge.SearchParams, clientID string) (bridge.SearchReport, error) {
	if err := params.Validate(); err != nil {
		return bridge.SearchReport{}, err
	}
	deadline := time.Now().Add(s.config.Limits.RequestTimeout)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	// Leave time for bounded client cleanup and transport publication of a
	// partial report instead of spending the entire request on native work.
	reserve := max(0, min(250*time.Millisecond, time.Until(deadline)/10))
	ctx, stop := context.WithDeadline(ctx, deadline.Add(-reserve))
	defer stop()
	report := bridge.SearchReport{Operation: params.Operation, Complete: true, Contexts: make([]bridge.SearchContext, len(params.ContextIDs))}
	work := make(chan int, len(params.ContextIDs))
	s.mu.Lock()
	for i, id := range params.ContextIDs {
		outcome := &report.Contexts[i]
		outcome.ContextID = id
		if record, ok := s.contexts[id]; ok {
			outcome.ProjectID = record.Context.ProjectID
			outcome.Root = record.Context.Root
			outcome.Profile = record.Context.Profile.Name
			work <- i
		} else {
			setSearchFailure(outcome, "failed", failure(contract.CodeUnknownContext, nil))
		}
	}
	s.mu.Unlock()
	close(work)

	arguments := map[string]any{"query": params.Query}
	limits := s.config.Limits
	workers := min(maxFanoutWorkers, limits.MaxContexts, limits.MaxInitializations, limits.MaxConcurrent)
	var group sync.WaitGroup
	for range min(workers, len(work)) {
		group.Go(func() {
			for index := range work {
				entry := &report.Contexts[index]
				if err := ctx.Err(); err != nil {
					setSearchFailure(entry, "pending", err)
					continue
				}
				s.searchOne(ctx, clientID, arguments, entry)
			}
		})
	}
	group.Wait()
	for i := range report.Contexts {
		if report.Contexts[i].State != "completed" {
			report.Complete = false
		}
	}
	return report, nil
}

func (s *Service) searchOne(ctx context.Context, clientID string, arguments map[string]any, entry *bridge.SearchContext) {
	select {
	case s.searchSlots <- struct{}{}:
		defer func() { <-s.searchSlots }()
	default:
		setSearchFailure(entry, "skipped", failure(contract.CodeOverloaded, nil))
		return
	}
	binding, err := s.Attach(ctx, bridge.Selection{ContextID: entry.ContextID}, clientID)
	if err != nil {
		setSearchError(entry, err)
		return
	}
	if binding == nil {
		setSearchError(entry, failure(contract.CodeUnknownContext, nil))
		return
	}
	result, metadata, callErr := binding.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: arguments}, 0)
	if err := errors.Join(callErr, binding.Release()); err != nil {
		setSearchError(entry, err)
		return
	}
	if result == nil || result.IsError {
		setSearchError(entry, failure(contract.CodeBackendFailure, nil))
		return
	}
	payload, err := json.Marshal(result)
	switch {
	case err != nil:
		setSearchError(entry, err)
	case len(payload) > maxSearchResult:
		setSearchFailure(entry, "skipped", failure(contract.CodeResourceExhausted, nil))
	default:
		entry.NativeResult = payload
		entry.Provenance = &bridge.SearchProvenance{
			BackendEpoch: strconv.FormatUint(metadata.Identity.BackendEpoch, 10),
			Generation:   strconv.FormatUint(metadata.Identity.Generation, 10),
			Sequence:     strconv.FormatUint(metadata.Sequence, 10),
			Revision:     metadata.Revision,
		}
		entry.State = "completed"
	}
}

func setSearchError(entry *bridge.SearchContext, err error) {
	reason := failureData(err)
	switch reason.Code {
	case contract.CodeTimeout:
		entry.State = "timed_out"
	case contract.CodeOverloaded, contract.CodeResourceExhausted:
		entry.State = "skipped"
	default:
		entry.State = "failed"
	}
	entry.Failure = reason
}

func setSearchFailure(entry *bridge.SearchContext, state string, err error) {
	entry.State = state
	entry.Failure = failureData(err)
}
