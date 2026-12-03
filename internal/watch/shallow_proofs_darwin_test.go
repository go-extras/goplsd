package watch

import (
	"context"
	"testing"
)

func TestSharedShallowProofAdmission(t *testing.T) {
	var pool SharedShallowProofs
	directories := []reuseShallowRoot{
		{bulkID: [32]byte{1}, membership: shallowDirectoryState{1}},
		{bulkID: [32]byte{2}, membership: shallowDirectoryState{1}},
	}
	producer := pool.start(directories)
	defer producer.finish()
	consumer := pool.start(directories)
	defer consumer.finish()

	var late shallowProofScan
	if !producer.check(t.Context(), 0, func() bool {
		late = pool.start(directories)
		return true
	}) {
		t.Fatal("producer did not verify")
	}
	defer late.finish()

	unexpected := func() bool {
		t.Error("matching earlier participant should share the completed proof")
		return false
	}
	if !consumer.check(t.Context(), 0, unexpected) {
		t.Fatal("eligible participant did not reuse")
	}
	if late.check(t.Context(), 0, func() bool { return false }) {
		t.Fatal("late participant accepted a pre-admission proof")
	}
	if consumer.check(t.Context(), 1, func() bool { return false }) {
		t.Fatal("different selection accepted a proof")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if consumer.check(ctx, 0, unexpected) {
		t.Fatal("canceled participant received proof")
	}
}

func TestSharedShallowProofRetainsOnlySuccessfulOverlap(t *testing.T) {
	var pool SharedShallowProofs
	directories := []reuseShallowRoot{{bulkID: [32]byte{1}, membership: shallowDirectoryState{1}}}
	reader := pool.start(directories)
	writer := pool.start(directories)
	ctx, cancel := context.WithCancel(t.Context())
	if !writer.check(ctx, 0, func() bool {
		cancel()
		return true
	}) {
		t.Fatal("native result was lost")
	}
	if reader.check(t.Context(), 0, func() bool { return false }) {
		t.Fatal("another scan consumed the canceled producer's result")
	}
	if !writer.check(t.Context(), 0, func() bool { return true }) {
		t.Fatal("successful proof was lost")
	}
	writer.finish()
	if !reader.check(t.Context(), 0, func() bool { return false }) {
		t.Fatal("completed producer left while an eligible reader was active")
	}
	reader.finish()
	if pool.active != 0 || pool.ready != nil {
		t.Fatal("proofs must not survive the last scan in a cohort")
	}
}
