//go:build unix

package gomcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shellServer runs a shell script as the server subprocess.
func shellServer(t *testing.T, script string) *StdioClient {
	t.Helper()
	c, err := NewStdioClient("sh", "-c", script)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// The server's own requests share our id space only by accident; one must
// not be taken for the response to a pending call.
func TestStdioClientIgnoresServerRequests(t *testing.T) {
	t.Parallel()
	c := shellServer(t, `read l
echo '{"jsonrpc":"2.0","id":1,"method":"ping"}'
echo '{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"x"}]}}'
read l`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tools, err := c.ListTools(ctx)
	if err != nil || len(tools) != 1 {
		t.Fatalf("tools = %v, %v", tools, err)
	}
}

func TestStdioClientCloseLetsServerExit(t *testing.T) {
	t.Parallel()
	if err := shellServer(t, `cat >/dev/null; exit 0`).Close(); err != nil {
		t.Fatalf("a server that exits on EOF must not be killed: %v", err)
	}
}

func TestStdioClientCloseKillsStuckServer(t *testing.T) {
	t.Parallel()
	c := shellServer(t, `exec sleep 60`)
	start := time.Now()
	if err := c.Close(); err == nil {
		t.Error("want the kill reported")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Close took %v", d)
	}
}

// A server that never reads fills the pipe; ctx must still bound the call.
func TestStdioClientBlockedWriteHonorsContext(t *testing.T) {
	t.Parallel()
	c := shellServer(t, `exec sleep 60`)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.CallTool(ctx, "x", map[string]any{"big": strings.Repeat("x", 1<<20)})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call outlived its context")
	}
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if len(c.pending) != 0 {
		t.Errorf("abandoned call left %d pending entries", len(c.pending))
	}
}

func TestStdioClientSendsCancelled(t *testing.T) {
	t.Parallel()
	got := filepath.Join(t.TempDir(), "second-line")
	c := shellServer(t, `read a; read b; echo "$b" >'`+got+`.tmp'; mv '`+got+`.tmp' '`+got+`'; read c`)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.CallTool(ctx, "slow", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		line, err := os.ReadFile(got)
		if err == nil {
			if s := string(line); !strings.Contains(s, "notifications/cancelled") || !strings.Contains(s, `"requestId":1`) {
				t.Fatalf("second line = %s", s)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no cancellation notice")
		}
	}
}
