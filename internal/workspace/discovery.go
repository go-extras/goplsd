package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

// ParseWorktrees parses Git's NUL-delimited machine format without quoting or
// trimming path characters. Locked/prunable records are descriptive only.
func ParseWorktrees(data []byte) ([]Checkout, error) {
	if len(data) == 0 || len(data) > commandLimit || data[len(data)-1] != 0 {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	var result []Checkout
	var record *Checkout
	for field := range bytes.SplitSeq(data, []byte{0}) {
		if len(field) == 0 {
			if record != nil {
				result = append(result, *record)
				record = nil
			}
			continue
		}
		key, value, _ := strings.Cut(string(field), " ")
		if key == "worktree" {
			if record != nil || value == "" || !filepath.IsAbs(value) {
				return nil, failure(contract.CodeInvalidConfiguration, nil)
			}
			record = &Checkout{Root: value, OriginalRoot: value}
			continue
		}
		if record == nil {
			return nil, failure(contract.CodeInvalidConfiguration, nil)
		}
		switch key {
		case "HEAD":
			record.HEAD = value
		case "branch":
			record.Branch = value
		case "detached":
			record.Detached = true
		case "bare":
			record.Bare = true
		case "locked":
			record.Locked, record.LockReason = true, value
		case "prunable":
			record.Prunable, record.PruneReason = true, value
		}
	}
	if record != nil || len(result) == 0 || len(result) > 4096 {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	return result, nil
}

// Discover observes Git metadata only. No operation creates, repairs, prunes,
// moves, or checks out worktrees, and failure never erases registration intent.
func (r *Resolver) Discover(ctx context.Context, p project.Project) ([]Checkout, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	root := p.ResolvedRoot
	if root == "" {
		var err error
		root, err = project.CanonicalPath(p.Root)
		if err != nil {
			return nil, failure(contract.CodeUnavailableRoot, err)
		}
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return []Checkout{{ID: "w-" + hashStrings(p.ID, root)[:32], Root: root, OriginalRoot: p.Root, Available: false, Generation: 1}}, nil
	}
	if p.Discovery == "none" {
		checkout, err := physicalCheckout(p.ID, Checkout{Root: root, OriginalRoot: p.Root}, "")
		return []Checkout{checkout}, err
	}
	environment := r.baseEnvironment()
	git, err := executablePath("git", environment)
	if err != nil {
		return nil, failure(contract.CodeInvalidConfiguration, err)
	}
	common, err := r.command(ctx, git, root, environmentList(environment), []string{"rev-parse", "--path-format=absolute", "--git-common-dir"})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, failure(contract.CodeBackendFailure, err)
		}
		// An explicitly absent Git marker is a normal Git-less Go directory.
		for current := root; ; current = filepath.Dir(current) {
			if _, markerErr := os.Lstat(filepath.Join(current, ".git")); markerErr == nil {
				return nil, failure(contract.CodeUnavailableRoot, err)
			}
			if filepath.Dir(current) == current {
				break
			}
		}
		checkout, physicalErr := physicalCheckout(p.ID, Checkout{Root: root, OriginalRoot: p.Root}, "")
		return []Checkout{checkout}, physicalErr
	}
	commonPath := strings.TrimSuffix(string(common), "\n")
	if !filepath.IsAbs(commonPath) {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	commonPath, err = project.CanonicalPath(commonPath)
	if err != nil {
		return nil, failure(contract.CodeUnavailableRoot, err)
	}
	data, err := r.command(ctx, git, root, environmentList(environment), []string{"worktree", "list", "--porcelain", "-z"})
	if err != nil {
		return nil, failure(contract.CodeBackendFailure, err)
	}
	checkouts, err := ParseWorktrees(data)
	if err != nil {
		return nil, err
	}
	for i := range checkouts {
		entry := &checkouts[i]
		if !entry.Bare {
			data, err := r.command(ctx, git, entry.Root, environmentList(environment), []string{"rev-parse", "--absolute-git-dir"})
			if err == nil {
				entry.GitDirectory = strings.TrimSuffix(string(data), "\n")
			} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, failure(contract.CodeBackendFailure, err)
			}
		}
		physical, err := physicalCheckout(p.ID, *entry, commonPath)
		if err != nil {
			return nil, err
		}
		*entry = physical
	}
	return checkouts, nil
}

func physicalCheckout(projectID string, checkout Checkout, common string) (Checkout, error) {
	canonical, err := project.CanonicalPath(checkout.Root)
	if err != nil {
		return Checkout{}, failure(contract.CodeUnavailableRoot, err)
	}
	checkout.Root = canonical
	checkout.RepositoryID = "r-" + hashStrings(projectID, common)[:32]
	rootToken, err := incarnation(canonical)
	if err != nil || checkout.Bare {
		checkout.ID = "w-" + hashStrings(projectID, canonical)[:32]
		checkout.Generation = 1
		return checkout, nil
	}
	metadataToken := ""
	if checkout.GitDirectory != "" {
		checkout.GitDirectory, err = project.CanonicalPath(checkout.GitDirectory)
		if err != nil {
			return Checkout{}, failure(contract.CodeUnavailableRoot, err)
		}
		metadataToken, err = incarnation(checkout.GitDirectory)
		if err != nil {
			return Checkout{}, failure(contract.CodeUnavailableRoot, err)
		}
	}
	checkout.Available = true
	checkout.ID = "w-" + hashStrings(projectID, rootToken, metadataToken)[:32]
	generation := sha256.Sum256([]byte(checkout.ID + "\x00" + canonical))
	checkout.Generation = binary.BigEndian.Uint64(generation[:8])
	if checkout.Generation == 0 {
		checkout.Generation = 1
	}
	return checkout, nil
}
