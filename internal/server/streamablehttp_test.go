package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startStreamableHTTP starts the streamable HTTP transport on a free address
// and returns that address. The server is shut down when the test ends.
func startStreamableHTTP(t *testing.T) string {
	t.Helper()

	srv := NewServer("test-server", "1.0.0")
	addr := getAvailableAddr(t)

	ctx, cancel := context.WithCancel(t.Context())
	errChan := make(chan error, 1)
	go func() {
		errChan <- srv.RunStreamableHTTP(ctx, addr)
	}()

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errChan:
			assert.NoError(t, err, "server should shut down without error")
		case <-time.After(2 * time.Second):
			t.Error("server did not shut down within timeout")
		}
	})

	waitForServer(t, addr, 2*time.Second)
	return addr
}

// TestRunStreamableHTTP_Health tests that the liveness endpoint answers 200.
// Probes need a target that is 200 when the process is healthy, which the MCP
// endpoint itself is not.
func TestRunStreamableHTTP_Health(t *testing.T) {
	addr := startStreamableHTTP(t)

	client := newTestClient(time.Second)
	resp, err := client.Get(fmt.Sprintf("http://%s%s", addr, HealthPath))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// TestRunStreamableHTTP_UnknownPath tests that only the MCP and health
// endpoints are served, so a proxy publishing one path publishes nothing else.
//
// "/mcp/" is in the list deliberately: MCPPath is registered as an exact
// pattern, and ServeMux only ever redirects towards a registered subtree, never
// away from one. A client or proxy that appends a trailing slash gets a 404, so
// clients must be configured with the exact path.
func TestRunStreamableHTTP_UnknownPath(t *testing.T) {
	addr := startStreamableHTTP(t)

	client := newTestClient(time.Second)
	for _, path := range []string{"/", "/sse", "/metrics", MCPPath + "/"} {
		t.Run(path, func(t *testing.T) {
			resp, err := client.Get(fmt.Sprintf("http://%s%s", addr, path))
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		})
	}
}

// postMCP posts one JSON-RPC message to the MCP endpoint and returns the
// response. The caller closes the body.
func postMCP(t *testing.T, addr, message string, headers map[string]string) *http.Response {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("http://%s%s", addr, MCPPath), strings.NewReader(message))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for name, value := range headers {
		req.Header.Set(name, value)
	}

	resp, err := newTestClient(2 * time.Second).Do(req)
	require.NoError(t, err)
	return resp
}

// TestRunStreamableHTTP_Initialize tests that a client can complete the MCP
// handshake against the MCP endpoint, and that the server issues no session:
// the transport is stateless.
func TestRunStreamableHTTP_Initialize(t *testing.T) {
	addr := startStreamableHTTP(t)

	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":` +
		`{"protocolVersion":"2025-06-18","capabilities":{},` +
		`"clientInfo":{"name":"test","version":"1.0.0"}}}`

	resp := postMCP(t, addr, initialize, nil)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("Mcp-Session-Id"),
		"a stateless streamable HTTP server should not issue a session id")

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), "protocolVersion")
}

// TestRunStreamableHTTP_DiscoverOffersModernProtocol tests that server/discover
// offers protocol version 2026-07-28.
//
// The SDK serves that version only from a stateless handler. A stateful one
// still answers the probe, but lists older versions only, and clients built on
// mcp-go (mcp-proxy, for one) treat such a reply as fatal rather than falling
// back to initialize, so they cannot connect at all.
func TestRunStreamableHTTP_DiscoverOffersModernProtocol(t *testing.T) {
	const modernProtocol = "2026-07-28"

	addr := startStreamableHTTP(t)

	const discover = `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"` + modernProtocol + `",` +
		`"io.modelcontextprotocol/clientCapabilities":{},` +
		`"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1.0.0"}}}}`

	resp := postMCP(t, addr, discover, map[string]string{
		"Mcp-Protocol-Version": modernProtocol,
		"Mcp-Method":           "server/discover",
	})
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	// The response is one JSON-RPC message, framed as a server-sent event
	// unless the server chose plain JSON.
	payload := string(body)
	if _, data, framed := strings.Cut(payload, "data: "); framed {
		payload, _, _ = strings.Cut(data, "\n")
	}

	var message struct {
		Result struct {
			SupportedVersions []string `json:"supportedVersions"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(payload), &message), "response body: %s", body)
	assert.Contains(t, message.Result.SupportedVersions, modernProtocol)
}

// TestRunStreamableHTTP_SessionMethodsNotAllowed tests that the MCP endpoint
// refuses the two methods that act on a session: GET, which opens a standalone
// server-to-client stream, and DELETE, which ends a session. A stateless
// server has no session for either to apply to.
func TestRunStreamableHTTP_SessionMethodsNotAllowed(t *testing.T) {
	addr := startStreamableHTTP(t)

	client := newTestClient(time.Second)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), method,
				fmt.Sprintf("http://%s%s", addr, MCPPath), http.NoBody)
			require.NoError(t, err)
			req.Header.Set("Accept", "text/event-stream")

			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
		})
	}
}

// TestRunStreamableHTTP_GracefulShutdown tests that cancelling the context
// shuts the server down without error.
func TestRunStreamableHTTP_GracefulShutdown(t *testing.T) {
	srv := NewServer("test-server", "1.0.0")
	addr := getAvailableAddr(t)

	ctx, cancel := context.WithCancel(t.Context())

	errChan := make(chan error, 1)
	go func() {
		errChan <- srv.RunStreamableHTTP(ctx, addr)
	}()

	waitForServer(t, addr, 2*time.Second)
	cancel()

	select {
	case err := <-errChan:
		require.NoError(t, err, "server should shut down gracefully")
	case <-time.After(2 * time.Second):
		t.Fatal("server did not shut down within timeout")
	}
}

// TestRunStreamableHTTP_InvalidAddress tests that a bad listen address is
// reported rather than silently ignored.
//
// The port is what makes this address invalid, so the failure comes out of
// parsing and never reaches a resolver: an unparseable host would send
// net.Listen to DNS, and a slow lookup would outlive the context, leaving the
// server to shut down cleanly and return nil.
func TestRunStreamableHTTP_InvalidAddress(t *testing.T) {
	srv := NewServer("test-server", "1.0.0")

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	err := srv.RunStreamableHTTP(ctx, "127.0.0.1:99999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid port")
}
