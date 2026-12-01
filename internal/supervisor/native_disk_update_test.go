package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/keeper"
)

func TestVersionedNativeDiskProof(t *testing.T) {
	pool, root, env, goExecutable := privateFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Second)
	defer cancel()
	declaration := filepath.Join(root, "main.go")
	consumer := filepath.Join(root, "consumer.go")
	priorTime := time.Date(2021, 1, 2, 0, 0, 0, 0, time.UTC)
	if err := os.WriteFile(declaration, []byte("package privatefixture\nfunc FirstChoice() string { return \"first\" }\nfunc OtherChoice() string { return \"other\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write := func(source string) {
		t.Helper()
		if err := os.WriteFile(consumer, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(consumer, priorTime, priorTime); err != nil {
			t.Fatal(err)
		}
	}
	write(beforeReference)
	session, err := pool.Open(ctx, fixtureSpec(root, env, goExecutable, 0))
	if err != nil {
		t.Fatal(err, unwrap(err))
	}
	if err := session.Barrier(ctx); err != nil {
		t.Fatal(err, unwrap(err))
	}
	agent, err := session.OpenMCP(ctx)
	if err != nil {
		t.Fatal(err, unwrap(err))
	}
	defer agent.Close()
	checkNativeChoice(t, ctx, agent, declaration, consumer, false)
	handle := session.keeper.Handle()
	disk := func(old, new string, expected bool) {
		t.Helper()
		before := sha256.Sum256([]byte(old))
		after := sha256.Sum256([]byte(new))
		params := map[string][]map[string]string{"changes": {{
			"uri": keeper.FileURI(consumer), "before": hex.EncodeToString(before[:]), "after": hex.EncodeToString(after[:]),
		}}}
		var reply struct {
			Applied bool   `json:"applied"`
			Session string `json:"session"`
		}
		err := session.keeper.Call(ctx, "goplsd/diskUpdateV1", params, &reply)
		if err != nil {
			t.Fatal("versioned native acknowledgement failed", err, unwrap(err))
		}
		if reply.Session != handle.SessionID || reply.Applied != expected {
			t.Fatalf("unexpected native update receipt, want applied=%t", expected)
		}
	}

	write(afterReference)
	disk("incorrect predecessor", afterReference, false)
	disk(beforeReference, "incorrect successor", false)
	disk(beforeReference, afterReference, true)
	checkNativeChoice(t, ctx, agent, declaration, consumer, true)

	buildChange := "//go:build linux\n\n" + afterReference
	write(buildChange)
	disk(afterReference, buildChange, false)
	write(beforeReference)
	disk(afterReference, beforeReference, true)
	checkNativeChoice(t, ctx, agent, declaration, consumer, false)

	if session.keeper.Handle() != handle {
		t.Fatal("changed the original native keeper")
	}
}

const beforeReference = "package privatefixture\nfunc CurrentChoice() string { return FirstChoice() }\n"
const afterReference = "package privatefixture\nfunc CurrentChoice() string { return OtherChoice() }\n"

func checkNativeChoice(t *testing.T, ctx context.Context, client *backend.MCPConnection, declaration, consumer string, changed bool) {
	t.Helper()
	for _, name := range []string{"FirstChoice", "OtherChoice"} {
		result, err := client.CallTool(ctx, &mcp.CallToolParams{
			Name:      "go_symbol_references",
			Arguments: map[string]any{"file": declaration, "symbol": name},
		})
		if err != nil || result == nil || result.IsError {
			t.Fatalf("references for %s failed: %v", name, err)
		}
		if len(result.Content) != 1 {
			t.Fatalf("unexpected result length for %s", name)
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("unexpected result shape for %s", name)
		}
		refersFromConsumer := (name == "OtherChoice") == changed
		expected := "The object has 1 references."
		if refersFromConsumer {
			expected = "The object has 2 references."
		}
		if !strings.HasPrefix(text.Text, expected) ||
			strings.Contains(text.Text, "Located in the file: "+filepath.ToSlash(consumer)+"\n") != refersFromConsumer {
			t.Fatalf("native result does not match expected references for %s, changed=%t", name, changed)
		}
	}
}
