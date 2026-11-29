package editguard

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestNativeProposalBindsSelectedEditorVersion(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	path := filepath.Join(root, "source.go")
	write(t, path, "package saved\n")
	policy := policyFor(t, root)
	uri := watch.PathURI(path)
	text := []byte("package before\n")
	documents := map[string]Document{uri: {Version: 37, Content: text}}
	result := native(diff(path))
	proposal, err := ValidateNativeDocuments(t.Context(), policy, "go_rename_symbol", result, documents)
	c.Assert(err, qt.IsNil)
	c.Assert(proposal.Preconditions, qt.HasLen, 1)
	condition := proposal.Preconditions[0]
	c.Assert(condition.Version, qt.IsNotNil)
	c.Assert(*condition.Version, qt.Equals, int32(37))
	digest := sha256.Sum256(text)
	c.Assert(condition.SHA256, qt.Equals, hex.EncodeToString(digest[:]))
	disk, err := ValidateNative(t.Context(), policy, "go_rename_symbol", result)
	c.Assert(err, qt.IsNil)
	c.Assert(disk.Preconditions[0].Version, qt.IsNil)
	c.Assert(disk.Preconditions[0].SHA256, qt.Not(qt.Equals), condition.SHA256)
	outside := filepath.Join(t.TempDir(), "foreign.go")
	write(t, outside, "package before\n")
	_, err = ValidateNativeDocuments(t.Context(), policy, "go_rename_symbol", native(diff(outside)), map[string]Document{watch.PathURI(outside): {Version: 1, Content: text}})
	c.Assert(err, qt.IsNotNil)
}
