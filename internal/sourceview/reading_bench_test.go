package sourceview_test

import (
	"encoding/json"
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-extras/goplsd/internal/sourceview"
)

// BenchmarkLateCallers compares the source path of four questions before and
// after sharing. Like the service, admit two source answers at once. The
// generated module has the size of the example in #789 without its contents.
func BenchmarkLateCallers(b *testing.B) {
	const count = 8062
	root, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	mod := filepath.Join(root, "go.mod")
	if err := os.WriteFile(mod, []byte("module example.test/late\ngo 1.27.0\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	var queries []json.RawMessage
	for i := range count {
		dir := filepath.Join(root, fmt.Sprintf("p%d", i/80))
		if i%80 == 0 {
			if err := os.Mkdir(dir, 0o700); err != nil {
				b.Fatal(err)
			}
		}
		src := fmt.Sprintf("package p\nfunc F%d() {}\n", i)
		if i < 4 {
			src += fmt.Sprintf("func Target%d() {}\nfunc Invoke%d() { Target%d() }\n", i, i, i)
			queries = append(queries, json.RawMessage(fmt.Sprintf(`{"symbol":"Target%d","direction":"callers"}`, i)))
		}
		src += "//" + strings.Repeat("x", 7200-len(src)-3) + "\n"
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.go", i)), []byte(src), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	view := &sourceview.View{Root: root, Build: build.Default, MaxFiles: count,
		Modules: []sourceview.Module{{Directory: root, Path: "example.test/late", GoMod: mod}}}
	for _, mode := range []string{"separate", "shared"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx, end := b.Context(), func() {}
				if mode == "shared" {
					ctx, end = sourceview.WithReading(ctx)
				}
				slots := make(chan struct{}, 2)
				var group sync.WaitGroup
				for i, args := range queries {
					group.Go(func() {
						slots <- struct{}{}
						defer func() { <-slots }()
						answer, err := view.Call(ctx, "go_call_hierarchy", args)
						if err != nil || !strings.Contains(answer.Text, fmt.Sprintf("Invoke%d", i)) {
							b.Errorf("callers of Target%d: %v, %s", i, err, answer.Text)
						}
					})
				}
				group.Wait()
				end()
			}
		})
	}
}
