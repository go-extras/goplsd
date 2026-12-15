//go:build darwin

package manager

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeStartupReusesCurrentIndexedInventory(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-time.Hour)
	for i := range 256 {
		path := filepath.Join(root, fmt.Sprintf("file-%03d.go", i))
		if err := os.WriteFile(path, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	indexed := Spec{Key: "indexed", ContextID: "indexed", ProjectID: "project", Root: root,
		ReadRoots: []string{root}, ProfileKey: "profile", ShardKey: "indexed-shard", Indexed: true}
	m := newTestManager(t, &fakeFactory{}, nil)
	indexLease := acquire(t, m, indexed, "index-client")
	indexSnapshot := nativeInventorySnapshot(m, indexLease)
	if indexSnapshot.Revision == "" || indexSnapshot.Bytes == 0 {
		t.Fatal("indexed startup did not record the checkout")
	}

	native := indexed
	native.Key, native.ContextID, native.ShardKey, native.Indexed = "native", "native", "native-shard", false
	nativeLease := acquire(t, m, native, "native-client")
	nativeSnapshot := nativeInventorySnapshot(m, nativeLease)
	if nativeSnapshot.Revision != indexSnapshot.Revision || nativeSnapshot.HashedBytes != 0 || nativeSnapshot.ReusedBytes != indexSnapshot.Bytes {
		t.Fatalf("native startup did not reuse the indexed proof: hashed=%d reused=%d bytes=%d", nativeSnapshot.HashedBytes, nativeSnapshot.ReusedBytes, indexSnapshot.Bytes)
	}
	if got := m.Status().NativeInventorySeeds; got != 1 {
		t.Fatalf("native inventory seeds = %d, want 1", got)
	}

	changed := filepath.Join(root, "file-000.go")
	if err := os.WriteFile(changed, []byte("package p\nconst Changed = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newer := native
	newer.Key, newer.ContextID = "native-after-edit", "native-after-edit"
	updatedLease := acquire(t, m, newer, "updated-client")
	updated := nativeInventorySnapshot(m, updatedLease)
	if updated.Revision == indexSnapshot.Revision || updated.Entries[changed].Digest != sha256.Sum256([]byte("package p\nconst Changed = true\n")) {
		t.Fatal("native startup accepted a stale indexed proof after the edit")
	}
	if got := m.Status().NativeInventorySeeds; got != 2 {
		t.Fatalf("native inventory seeds after edit = %d, want 2", got)
	}

	extra := t.TempDir()
	extraFile := filepath.Join(extra, "separate.go")
	if err := os.WriteFile(extraFile, []byte("package separate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wider := native
	wider.Key, wider.ContextID, wider.ReadRoots = "wider", "wider", []string{root, extra}
	widerLease := acquire(t, m, wider, "wider-client")
	widerSnapshot := nativeInventorySnapshot(m, widerLease)
	if widerSnapshot.Entries[extraFile].Digest != sha256.Sum256([]byte("package separate\n")) {
		t.Fatal("native startup omitted the wider scope")
	}
	if _, seeded, err := m.seedInventory(t.Context(), widerLease.entry); err != nil || seeded {
		t.Fatalf("indexed proof was eligible for a wider scope: seeded=%t err=%v", seeded, err)
	}
	if got := m.Status().NativeInventorySeeds; got != 2 {
		t.Fatalf("wider scope added a native seed: %d", got)
	}
}
