package watch

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCheckoutHintsRetireOnRootReplacement(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("exercises inotify and FSEvents root invalidation")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "checkout")
	if err = os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	options, err := Pin(testOptions(root))
	if err != nil {
		t.Fatal(err)
	}
	before, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, err := OpenCheckoutHints(ctx, root, before, options)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	woke := make(chan struct{}, 1)
	go func() {
		defer close(done)
		h.Run(ctx, func() {
			select {
			case woke <- struct{}{}:
			default:
			}
		})
	}()
	defer func() {
		cancel()
		<-done
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err = os.Rename(root, filepath.Join(base, "old")); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if ctx.Err() != nil {
			t.Fatal("observer survived root replacement until timeout")
		}
	case <-ctx.Done():
		t.Fatal("observer kept watching retired checkout")
	}
	select {
	case <-woke:
	default:
		t.Fatal("root replacement did not wake reconciliation")
	}
	if _, err := ScanReuse(t.Context(), options, before); err == nil {
		t.Fatal("replacement checkout inherited the old authority")
	}
}
