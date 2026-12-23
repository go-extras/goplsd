package service

import (
	"context"
	"encoding/json"
	"strconv"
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
	// Leave time to encode and publish a partial report after native work expires.
	reserve := max(0, min(250*time.Millisecond, time.Until(deadline)/10))
	ctx, stop := context.WithDeadline(ctx, deadline.Add(-reserve))
	defer stop()
	report := bridge.SearchReport{Operation: params.Operation, Complete: true, Contexts: make([]bridge.SearchContext, len(params.ContextIDs))}
	work := make([]int, 0, len(params.ContextIDs))
	s.mu.Lock()
	for i, id := range params.ContextIDs {
		outcome := &report.Contexts[i]
		outcome.ContextID = id
		if record, ok := s.contexts[id]; ok {
			outcome.ProjectID = record.Context.ProjectID
			outcome.Root = record.Context.Root
			outcome.Profile = record.Context.Profile.Name
			outcome.State = "pending"
			work = append(work, i)
		} else {
			setSearchFailure(outcome, "failed", failure(contract.CodeUnknownContext, nil))
		}
	}
	s.mu.Unlock()
	arguments := map[string]any{"query": params.Query}
	limits := s.config.Limits
	workers := min(maxFanoutWorkers, limits.MaxContexts, limits.MaxInitializations, limits.MaxConcurrent)
	results := make(chan searchObservation, len(work))
	inFlight := 0
	for (len(work) != 0 || inFlight != 0) && ctx.Err() == nil {
		if len(work) != 0 && inFlight < workers {
			index := work[0]
			work = work[1:]
			entry := &report.Contexts[index]
			if err := s.startSearch(ctx, clientID, arguments, index, *entry, results); err != nil {
				setSearchError(entry, err)
			} else {
				entry.State = ""
				inFlight++
			}
			continue
		}
		select {
		case result := <-results:
			report.Contexts[result.index] = result.entry
			inFlight--
		case <-ctx.Done():
		}
	}
	// Prefer completed observations already queued when the work deadline
	// expires. Workers publish copies and never modify the returned report.
	for len(results) != 0 {
		result := <-results
		report.Contexts[result.index] = result.entry
	}

	for i := range report.Contexts {
		entry := &report.Contexts[i]
		switch entry.State {
		case "pending":
			setSearchFailure(entry, "pending", ctx.Err())
		case "":
			setSearchError(entry, ctx.Err())
		}
		report.Complete = report.Complete && entry.State == "completed"
	}
	return report, nil
}

type searchObservation struct {
	index int
	entry bridge.SearchContext
}

func (s *Service) startSearch(ctx context.Context, clientID string, arguments map[string]any, index int, entry bridge.SearchContext, results chan<- searchObservation) error {
	select {
	case s.searchSlots <- struct{}{}:
	default:
		return failure(contract.CodeOverloaded, nil)
	}
	finish, err := s.admitOperation(ctx)
	if err != nil {
		<-s.searchSlots
		return err
	}
	go func() {
		defer finish()
		defer func() { <-s.searchSlots }()
		binding, err := s.Attach(ctx, bridge.Selection{ContextID: entry.ContextID}, clientID)
		switch {
		case err != nil:
			setSearchError(&entry, err)
		case binding == nil:
			setSearchError(&entry, failure(contract.CodeUnknownContext, nil))
		default:
			runNativeSearch(ctx, binding, arguments, &entry)
		}
		results <- searchObservation{index: index, entry: entry}
		// Keep the slot and service operation charged until the bounded
		// native close finishes. Its failure is diagnostic, independent of
		// the already validated observation.
		if binding != nil {
			if err := binding.Release(); err != nil {
				s.config.Logger.Warn("search_binding_close", "code", failureData(err).Code)
			}
		}
	}()
	return nil
}

func runNativeSearch(ctx context.Context, binding bridge.Binding, arguments map[string]any, entry *bridge.SearchContext) {
	result, metadata, err := binding.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: arguments}, 0)
	if err != nil {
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
		entry.Incomplete = bridge.Incomplete(binding)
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
