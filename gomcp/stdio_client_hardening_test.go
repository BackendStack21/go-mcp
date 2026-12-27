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

func shortCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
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

// Some legacy servers exit, or go silent, when anything but initialize comes
// first, so that is what a stdio server must be sent first.
func TestStdioInitializeComesFirst(t *testing.T) {
	t.Parallel()
	c := shellServer(t, `read l; case "$l" in *'"initialize"'*) ;; *) exit 1 ;; esac
echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"old","version":"1"}}}'
read l`)
	res, err := c.Initialize(shortCtx(t), "c", "1")
	if err != nil || res.ProtocolVersion != ProtocolVersion20250618 {
		t.Fatalf("Initialize = %+v, %v", res, err)
	}
}

func TestStdioInitializeModernOnlyServer(t *testing.T) {
	t.Parallel()
	c := shellServer(t, `read l
echo '{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}'
read l; case "$l" in *'"server/discover"'*) ;; *) exit 1 ;; esac
echo '{"jsonrpc":"2.0","id":2,"result":{"resultType":"complete","supportedVersions":["2026-07-28"]}}'
read l`)
	res, err := c.Initialize(shortCtx(t), "c", "1")
	if err != nil || res.ProtocolVersion != ProtocolVersion20260728 {
		t.Fatalf("Initialize = %+v, %v", res, err)
	}
}

// A server that cannot read a request's id answers with a null one. The
// caller must see that error rather than wait forever.
func TestStdioNullIDErrorReachesCaller(t *testing.T) {
	t.Parallel()
	c := shellServer(t, `read l; echo '{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"too large"}}'; read l`)
	_, err := c.CallTool(shortCtx(t), "x", nil)
	var re *RPCError
	if !errors.As(err, &re) || re.Code != ErrCodeInvalidRequest {
		t.Fatalf("err = %v", err)
	}
}

// While the server is not reading, calls whose context ends in the queue must
// neither pile up nor run later.
func TestStdioQueuedCallsAreDropped(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "log")
	resume := log + ".go"
	c := shellServer(t, `while [ ! -e '`+resume+`' ]; do sleep 0.02; done; cat >'`+log+`'`)
	big := map[string]any{"a": strings.Repeat("x", 1<<20)}
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		if _, err := c.CallTool(ctx, "t", big); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		cancel()
	}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.CallTool(done, "t", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if err := os.WriteFile(resume, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var got string
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(got, "notifications/cancelled"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no cancellation in %d bytes", len(got))
		}
		b, _ := os.ReadFile(log)
		got = string(b)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), `"tools/call"`); n != 1 {
		t.Errorf("server received %d calls, want only the one already started", n)
	}
}

// A null-id error is about the largest request outstanding: only size makes
// a line of ours unreadable. So a small call is not blamed for a big one that
// timed out, and a big one is not left hanging because of a small one.
func TestStdioNullIDErrorAttribution(t *testing.T) {
	t.Parallel()
	const tooLarge = `echo '{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"too large"}}'`
	big := map[string]any{"a": strings.Repeat("x", 1000)}
	timeOut := func(c *StdioClient, args map[string]any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := c.CallTool(ctx, "t", args); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	}

	c := shellServer(t, `read a; read cancelled; read b; `+tooLarge+`
echo '{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"mine"}]}}'; read c`)
	timeOut(c, big) // the server goes on to refuse this one
	if out, err := c.CallTool(shortCtx(t), "t", nil); err != nil || out != "mine" {
		t.Errorf("small after big: %q, %v", out, err)
	}

	// An error that is not about reading a request belongs to nobody.
	c = shellServer(t, `read a; read cancelled; read b
echo '{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"what is cancelled?"}}'; `+tooLarge+`; read c`)
	timeOut(c, nil)
	var re *RPCError
	if _, err := c.CallTool(shortCtx(t), "t", big); !errors.As(err, &re) || re.Code != ErrCodeInvalidRequest {
		t.Errorf("big after small: %v", err)
	}
}

// However odd the error, a call whose answer it is does not hang.
func TestStdioOddErrorsReachCaller(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{
		`{"id":1,"error":"boom"}`,
		`{"id":1,"error":{"code":"E"}}`,
		`{"id":1,"error":{"code":-32000.0,"message":"m"}}`,
		`{"id":null,"error":{"code":-32600.0,"message":"too big"}}`,
	} {
		c := shellServer(t, `read a; echo '`+reply+`'; read b`)
		if _, err := c.CallTool(shortCtx(t), "t", nil); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: err = %v", reply, err)
		}
	}
}

// Some servers wrongly answer notifications. That must not be taken for the
// answer to the call that happens to be waiting.
func TestStdioAnsweredNotificationIsIgnored(t *testing.T) {
	t.Parallel()
	c := shellServer(t, `read a; read b
echo '{"id":null,"error":{"code":-32601,"message":"no such notification"}}'
echo '{"id":null,"result":null,"error":null}'
echo '{"id":1,"result":{"content":[{"text":"mine"}]}}'; read c`)
	if err := c.NotifyInitialized(shortCtx(t)); err != nil {
		t.Fatal(err)
	}
	if out, err := c.CallTool(shortCtx(t), "t", nil); err != nil || out != "mine" {
		t.Errorf("CallTool = %q, %v", out, err)
	}
}

func TestStdioAbandonedRecordKeepsLargest(t *testing.T) {
	c := &StdioClient{pending: map[int64]stdioCall{}, abandoned: map[int64]int{}}
	for id := int64(1); id <= maxAbandoned+10; id++ {
		c.pending[id] = stdioCall{size: 10}
		c.abandon(id)
	}
	c.pending[5000] = stdioCall{size: 99}
	c.abandon(5000)
	if len(c.abandoned) != maxAbandoned || c.abandoned[5000] != 99 {
		t.Errorf("%d recorded, largest = %d", len(c.abandoned), c.abandoned[5000])
	}
}
