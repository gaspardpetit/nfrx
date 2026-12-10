package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	protocol "github.com/mark3labs/mcp-go/mcp"

	"github.com/gaspardpetit/nfrx/modules/mcp/agent/internal/mcpclient"
)

func TestStdioProviderDrainsStderr(t *testing.T) {
	p := testStdioProvider(t, "stderr")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := p.call(ctx, []byte(`{"id":1,"method":"tools/list"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestStdioProviderRecoversFromBlockedWrite(t *testing.T) {
	p := testStdioProvider(t, "blocked")
	init := []byte(`{"id":1,"method":"initialize"}`)
	first, err := p.call(t.Context(), init)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := p.call(ctx, []byte(`{"id":2,"method":"tools/call","params":{"text":"`+strings.Repeat("x", 1<<20)+`"}}`))
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked request returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked subprocess write survived the request deadline")
	}

	nextCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	second, err := p.call(nextCtx, init)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first, second) {
		t.Fatal("expected a newly initialized child with a different process ID")
	}
}

func testStdioProvider(t *testing.T, mode string) *stdioProvider {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	p := &stdioProvider{ctx: ctx, config: mcpclient.StdioConfig{
		Command: executable,
		Args:    []string{"-test.run=^TestStdioChild$", "--", mode},
	}}
	t.Cleanup(func() {
		cancel()
		p.close()
	})
	return p
}

func TestStdioChild(t *testing.T) {
	if len(os.Args) < 4 || os.Args[len(os.Args)-2] != "--" {
		return
	}
	mode := os.Args[len(os.Args)-1]
	if mode == "stderr" {
		if _, err := os.Stderr.Write(bytes.Repeat([]byte("diagnostic\n"), 1<<17)); err != nil {
			os.Exit(1)
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			os.Exit(1)
		}
		if req.ID == nil {
			continue
		}
		result := `{"tools":[]}`
		if req.Method == "initialize" {
			result = fmt.Sprintf(`{"protocolVersion":%q,"capabilities":{},"serverInfo":{"name":"test","version":%q}}`,
				protocol.LATEST_PROTOCOL_VERSION, strconv.Itoa(os.Getpid()))
		}
		if _, err := fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n", req.ID, result); err != nil {
			os.Exit(1)
		}
		if mode == "blocked" {
			time.Sleep(time.Minute)
			os.Exit(1)
		}
	}
	os.Exit(0)
}
