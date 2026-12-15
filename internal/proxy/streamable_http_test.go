package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drawdy/MCP-Proxy/internal/backend"
	"github.com/drawdy/MCP-Proxy/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yosida95/uritemplate/v3"
)

type staticHeaderTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t *staticHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	for k, v := range t.headers {
		clone.Header.Set(k, v)
	}
	return t.base.RoundTrip(clone)
}

func newTestProxyWithOptions(t *testing.T, cfg map[string]config.ServerConfig, opts Options) (*backend.Manager, *httptest.Server) {
	t.Helper()
	m := backend.NewManager(config.Config{MCPServers: cfg}, nil)
	m.Start(context.Background())
	t.Cleanup(m.Close)
	waitFor(t, 5*time.Second, func() bool { return m.ConnectedCount() == len(cfg) })

	h, err := NewHandler(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(h)
	t.Cleanup(func() {
		front.CloseClientConnections()
		front.Close()
	})
	return m, front
}

func connectStreamableClient(t *testing.T, endpoint string, clientOpts *mcp.ClientOptions, httpClient *http.Client) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c := mcp.NewClient(&mcp.Implementation{Name: "streamable-test", Version: "1.0.0"}, clientOpts)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("connect streamable %s: %v", endpoint, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStreamableHTTPProxyAggregatedConcurrentAndRecovery(t *testing.T) {
	flaky, healthy := richBackend(), richBackend()
	imageBytes, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+/pWQAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	healthy.AddTool(&mcp.Tool{Name: "image", InputSchema: json.RawMessage(`{"type":"object"}`)}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.TextContent{Text: "image-start"},
			&mcp.ImageContent{Data: imageBytes, MIMEType: "image/png"},
			&mcp.TextContent{Text: "image-end"},
		}}, nil
	})

	var down atomic.Bool
	flakyHandler := mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return flaky }, nil)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		flakyHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(first.Close)
	second := backendHTTP(t, healthy)

	manager, front := newTestProxyWithOptions(t, map[string]config.ServerConfig{
		"demo":   {Type: "sse", URL: first.URL},
		"stable": {Type: "sse", URL: second.URL},
	}, Options{})
	endpoint := front.URL + "/mcp"

	baselineWatchers := watcherCount()

	var demoChanged, stableChanged atomic.Int64
	firstClient := connectStreamableClient(t, endpoint, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { demoChanged.Add(1) },
	}, nil)
	secondClient := connectStreamableClient(t, endpoint, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { stableChanged.Add(1) },
	}, nil)

	assertEchoTool(t, firstClient, "first-streamable")
	assertEchoTool(t, secondClient, "second-streamable")
	assertRichCapabilities(t, firstClient)

	// Verify stable.echo and mixed text/image content over Streamable HTTP.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stableRes, err := secondClient.CallTool(ctx, &mcp.CallToolParams{Name: "stable.echo", Arguments: map[string]any{"text": "stable-ok"}})
	if err != nil || stableRes.IsError || stableRes.Content[0].(*mcp.TextContent).Text != "stable-ok" {
		t.Fatalf("stable.echo failed: %v %+v", err, stableRes)
	}
	imgRes, err := secondClient.CallTool(ctx, &mcp.CallToolParams{Name: "stable.image", Arguments: map[string]any{}})
	if err != nil || imgRes.IsError || len(imgRes.Content) != 3 {
		t.Fatalf("stable.image failed: %v %+v", err, imgRes)
	}
	imgBlock, ok := imgRes.Content[1].(*mcp.ImageContent)
	if !ok || imgBlock.MIMEType != "image/png" || !bytes.Equal(imgBlock.Data, imageBytes) {
		t.Fatalf("image block corrupted: %#v", imgRes.Content[1])
	}

	// Closing one client does not disrupt the other or backend connections.
	if err := firstClient.Close(); err != nil {
		t.Fatalf("close firstClient: %v", err)
	}
	assertEchoTool(t, secondClient, "survived-close")
	if manager.ConnectedCount() != 2 {
		t.Fatalf("connected = %d, want 2", manager.ConnectedCount())
	}

	// Dynamic capability add/remove notifies connected Streamable HTTP client.
	beforeAdd := stableChanged.Load()
	addEcho(flaky, "live")
	waitFor(t, 5*time.Second, func() bool {
		return stableChanged.Load() > beforeAdd
	})
	waitFor(t, 5*time.Second, func() bool {
		r, e := secondClient.ListTools(context.Background(), nil)
		if e != nil {
			return false
		}
		for _, tool := range r.Tools {
			if tool.Name == "demo.live" {
				return true
			}
		}
		return false
	})

	beforeRemove := stableChanged.Load()
	flaky.RemoveTools("live")
	waitFor(t, 5*time.Second, func() bool {
		return stableChanged.Load() > beforeRemove
	})
	waitFor(t, 5*time.Second, func() bool {
		r, e := secondClient.ListTools(context.Background(), nil)
		if e != nil {
			return false
		}
		for _, tool := range r.Tools {
			if tool.Name == "demo.live" {
				return false
			}
		}
		return true
	})

	// Disconnect demo backend and verify recovery while stable stays healthy.
	down.Store(true)
	first.CloseClientConnections()
	first.Close()
	waitFor(t, 5*time.Second, func() bool { return manager.ConnectedCount() == 1 })
	waitFor(t, 5*time.Second, func() bool {
		r, e := secondClient.ListTools(context.Background(), nil)
		if e != nil {
			return false
		}
		for _, tool := range r.Tools {
			if tool.Name == "demo.echo" {
				return false
			}
		}
		return true
	})
	if r, e := secondClient.CallTool(context.Background(), &mcp.CallToolParams{Name: "stable.echo", Arguments: map[string]any{"text": "still-up"}}); e != nil || r.IsError {
		t.Fatalf("healthy backend affected during demo outage: %v %+v", e, r)
	}

	recovered := richBackend()
	listener, err := net.Listen("tcp", first.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	restored := httptest.NewUnstartedServer(mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return recovered }, nil))
	restored.Listener.Close()
	restored.Listener = listener
	restored.Start()
	t.Cleanup(func() {
		manager.Close()
		restored.CloseClientConnections()
		restored.Close()
	})

	waitFor(t, 5*time.Second, func() bool { return manager.ConnectedCount() == 2 })
	waitFor(t, 5*time.Second, func() bool {
		r, e := secondClient.ListTools(context.Background(), nil)
		if e != nil {
			return false
		}
		for _, tool := range r.Tools {
			if tool.Name == "demo.echo" {
				return true
			}
		}
		return false
	})
	assertEchoTool(t, secondClient, "recovered-streamable")

	if err := secondClient.Close(); err != nil {
		t.Fatalf("close secondClient: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool {
		return watcherCount() == baselineWatchers
	})
}

func TestStreamableHTTPPerBackendIsolationAndUnprefixed(t *testing.T) {
	flaky, healthy := richBackend(), richBackend()
	var down atomic.Bool
	flakyHandler := mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return flaky }, nil)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		flakyHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(first.Close)
	second := backendHTTP(t, healthy)

	manager, front := newTestProxyWithOptions(t, map[string]config.ServerConfig{
		"demo":   {Type: "sse", URL: first.URL},
		"stable": {Type: "sse", URL: second.URL},
	}, Options{})

	demoClient := connectStreamableClient(t, front.URL+"/mcp/demo", nil, nil)
	stableClient := connectStreamableClient(t, front.URL+"/mcp/stable", nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// /mcp/demo exposes unprefixed tool, prompt, resources, and templates.
	tools, err := demoClient.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "echo" {
		t.Fatalf("/mcp/demo tools = %#v, want [echo]", tools.Tools)
	}
	callRes, err := demoClient.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "per-backend"}})
	if err != nil || callRes.IsError || callRes.Content[0].(*mcp.TextContent).Text != "per-backend" {
		t.Fatalf("/mcp/demo call echo failed: %v %+v", err, callRes)
	}

	prompts, err := demoClient.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts.Prompts) != 1 || prompts.Prompts[0].Name != "greet" {
		t.Fatalf("/mcp/demo prompts = %#v, want [greet]", prompts.Prompts)
	}
	promptRes, err := demoClient.GetPrompt(ctx, &mcp.GetPromptParams{Name: "greet", Arguments: map[string]string{"who": "alice"}})
	if err != nil || promptRes.Messages[0].Content.(*mcp.TextContent).Text != "Hello alice" {
		t.Fatalf("/mcp/demo get prompt failed: %v %+v", err, promptRes)
	}

	resources, err := demoClient.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resources.Resources) != 2 {
		t.Fatalf("/mcp/demo resources = %d, want 2", len(resources.Resources))
	}
	for _, res := range resources.Resources {
		if strings.HasPrefix(res.URI, "mcp-proxy-") || strings.HasPrefix(res.Name, "demo.") {
			t.Fatalf("unexpected namespacing on single backend resource: %+v", res)
		}
	}
	readRes, err := demoClient.ReadResource(ctx, &mcp.ReadResourceParams{URI: "test://fixed"})
	if err != nil || len(readRes.Contents) != 1 || readRes.Contents[0].URI != "test://fixed" || readRes.Contents[0].Text != "test://fixed" {
		t.Fatalf("/mcp/demo read resource failed: %v %+v", err, readRes)
	}

	templates, err := demoClient.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(templates.ResourceTemplates) != 3 {
		t.Fatalf("/mcp/demo templates = %d, want 3", len(templates.ResourceTemplates))
	}
	for _, tmplRes := range templates.ResourceTemplates {
		if strings.HasPrefix(tmplRes.URITemplate, "mcp-proxy-") || strings.HasPrefix(tmplRes.Name, "demo.") {
			t.Fatalf("unexpected namespacing on single backend template: %+v", tmplRes)
		}
		parsed, err := uritemplate.New(tmplRes.URITemplate)
		if err != nil {
			t.Fatal(err)
		}
		expanded, err := parsed.Expand(uritemplate.Values{"id": uritemplate.String("7"), "path": uritemplate.String("a/b"), "q": uritemplate.String("hi"), "lang": uritemplate.String("en"), "segments": uritemplate.List("x"), "keys": uritemplate.KV("k", "v")})
		if err != nil {
			t.Fatal(err)
		}
		out, err := demoClient.ReadResource(ctx, &mcp.ReadResourceParams{URI: expanded})
		if err != nil || out.Contents[0].URI != expanded || out.Contents[0].Text != expanded {
			t.Fatalf("/mcp/demo read expanded template %s failed: %v %+v", expanded, err, out)
		}
	}

	// Verify /mcp/stable has its own isolated tools and does not expose demo.
	stableTools, err := stableClient.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(stableTools.Tools) != 1 || stableTools.Tools[0].Name != "echo" {
		t.Fatalf("/mcp/stable tools = %#v, want [echo]", stableTools.Tools)
	}

	// Verify Mcp-Session-Id from /mcp/demo is rejected on /mcp/stable.
	demoSessionID := demoClient.ID()
	if demoSessionID == "" {
		t.Fatal("expected non-empty Mcp-Session-Id for Streamable HTTP client")
	}
	crossReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/mcp/stable", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	crossReq.Header.Set("Content-Type", "application/json")
	crossReq.Header.Set("Accept", "application/json, text/event-stream")
	crossReq.Header.Set("Mcp-Session-Id", demoSessionID)
	crossResp, err := http.DefaultClient.Do(crossReq)
	if err != nil {
		t.Fatal(err)
	}
	crossResp.Body.Close()
	if crossResp.StatusCode == http.StatusOK {
		t.Fatalf("cross-backend session ID was unexpectedly accepted: %s", crossResp.Status)
	}

	// Unknown backend and extra path segments return 404.
	for _, path := range []string{"/mcp/unknown", "/mcp/demo/extra"} {
		resp, err := http.Get(front.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, resp.StatusCode)
		}
	}

	// Disconnecting demo removes tools from /mcp/demo without affecting /mcp/stable, and reconnect restores them.
	down.Store(true)
	first.CloseClientConnections()
	first.Close()
	waitFor(t, 5*time.Second, func() bool { return manager.ConnectedCount() == 1 })
	waitFor(t, 5*time.Second, func() bool {
		r, e := demoClient.ListTools(context.Background(), nil)
		return e == nil && len(r.Tools) == 0
	})
	if r, e := stableClient.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "isolated"}}); e != nil || r.IsError {
		t.Fatalf("/mcp/stable affected by /mcp/demo outage: %v %+v", e, r)
	}

	recovered := richBackend()
	listener, err := net.Listen("tcp", first.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	restored := httptest.NewUnstartedServer(mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return recovered }, nil))
	restored.Listener.Close()
	restored.Listener = listener
	restored.Start()
	t.Cleanup(func() {
		manager.Close()
		restored.CloseClientConnections()
		restored.Close()
	})

	waitFor(t, 5*time.Second, func() bool { return manager.ConnectedCount() == 2 })
	waitFor(t, 5*time.Second, func() bool {
		r, e := demoClient.ListTools(context.Background(), nil)
		return e == nil && len(r.Tools) == 1 && r.Tools[0].Name == "echo"
	})
}

func TestStreamableHTTPPerBackendNormalizedTools(t *testing.T) {
	b := mcp.NewServer(&mcp.Implementation{Name: "names", Version: "1"}, nil)
	originals := []string{"a b", "a?b", "a_b", strings.Repeat("x", 200), strings.Repeat("x", 199) + "y", "你好", "foo--bar"}
	for _, name := range originals {
		b.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: r.Params.Name}}}, nil
		})
	}
	h := backendHTTP(t, b)
	_, front := newTestProxyWithOptions(t, map[string]config.ServerConfig{
		"demo": {Type: "sse", URL: h.URL},
	}, Options{})

	s := connectStreamableClient(t, front.URL+"/mcp/demo", nil, nil)
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != len(originals) {
		t.Fatalf("tools count = %d, want %d", len(tools.Tools), len(originals))
	}
	for _, orig := range originals {
		exposed := singleBackendName(orig, map[string]string{})
		res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: exposed, Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("call %q (%q): %v", orig, exposed, err)
		}
		if res.IsError || res.Content[0].(*mcp.TextContent).Text != orig {
			t.Fatalf("wrong original tool route for %q: %+v", orig, res)
		}
	}
}

func TestBearerAuthAndScopes(t *testing.T) {
	b := richBackend()
	h := backendHTTP(t, b)
	const secret = "top-secret-token"

	assertUnauthorized := func(t *testing.T, url, authHeader string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("POST %s (auth=%q) status = %d, want 401", url, authHeader, resp.StatusCode)
		}
		if resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("missing WWW-Authenticate=Bearer header on %s: %q", url, resp.Header.Get("WWW-Authenticate"))
		}
	}

	authHTTPClient := func(scheme string) *http.Client {
		return &http.Client{
			Transport: &staticHeaderTransport{
				base:    http.DefaultTransport,
				headers: map[string]string{"Authorization": scheme + " " + secret},
			},
		}
	}

	t.Run("scope=all", func(t *testing.T) {
		_, front := newTestProxyWithOptions(t, map[string]config.ServerConfig{"demo": {Type: "sse", URL: h.URL}}, Options{
			AuthToken: secret,
		})

		for _, path := range []string{"/mcp", "/mcp/demo", "/mcp/unknown", "/sse"} {
			for _, badAuth := range []string{"", "Bearer wrong", "Basic dXNlcjpwYXNz"} {
				assertUnauthorized(t, front.URL+path, badAuth)
			}
		}

		// Health endpoints and CORS preflight do not require auth.
		for _, path := range []string{"/healthz", "/readyz"} {
			resp, err := http.Get(front.URL + path)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
			}
		}
		preReq, _ := http.NewRequest(http.MethodOptions, front.URL+"/mcp", nil)
		preResp, err := http.DefaultClient.Do(preReq)
		if err != nil {
			t.Fatal(err)
		}
		preResp.Body.Close()
		if preResp.StatusCode != http.StatusNoContent {
			t.Fatalf("OPTIONS /mcp = %d, want 204", preResp.StatusCode)
		}

		// Valid Bearer token (and case-insensitive "bearer") works on /mcp, /mcp/demo, /sse.
		s1 := connectStreamableClient(t, front.URL+"/mcp", nil, authHTTPClient("Bearer"))
		assertEchoTool(t, s1, "auth-mcp")

		s2 := connectStreamableClient(t, front.URL+"/mcp/demo", nil, authHTTPClient("bearer"))
		res, err := s2.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "auth-demo"}})
		if err != nil || res.IsError || res.Content[0].(*mcp.TextContent).Text != "auth-demo" {
			t.Fatalf("/mcp/demo authenticated call failed: %v %+v", err, res)
		}

		sseClient := mcp.NewClient(&mcp.Implementation{Name: "auth-sse", Version: "1"}, nil)
		sseSession, err := sseClient.Connect(context.Background(), &mcp.SSEClientTransport{
			Endpoint:   front.URL + "/sse",
			HTTPClient: authHTTPClient("Bearer"),
		}, nil)
		if err != nil {
			t.Fatalf("authenticated SSE connect failed: %v", err)
		}
		t.Cleanup(func() { _ = sseSession.Close() })
		assertEchoTool(t, sseSession, "auth-sse")
	})

	t.Run("scope=mcp", func(t *testing.T) {
		_, front := newTestProxyWithOptions(t, map[string]config.ServerConfig{"demo": {Type: "sse", URL: h.URL}}, Options{
			AuthToken: secret,
			AuthScope: "mcp",
		})
		assertUnauthorized(t, front.URL+"/mcp", "")
		assertUnauthorized(t, front.URL+"/mcp/demo", "")

		sseSession := connectClient(t, front.URL+"/sse")
		t.Cleanup(func() { _ = sseSession.Close() })
		assertEchoTool(t, sseSession, "unauthenticated-sse")

		s := connectStreamableClient(t, front.URL+"/mcp", nil, authHTTPClient("Bearer"))
		assertEchoTool(t, s, "authenticated-mcp")
	})

	t.Run("scope=sse", func(t *testing.T) {
		_, front := newTestProxyWithOptions(t, map[string]config.ServerConfig{"demo": {Type: "sse", URL: h.URL}}, Options{
			AuthToken: secret,
			AuthScope: "sse",
		})
		assertUnauthorized(t, front.URL+"/sse", "")

		s := connectStreamableClient(t, front.URL+"/mcp", nil, nil)
		assertEchoTool(t, s, "unauthenticated-mcp")

		sDemo := connectStreamableClient(t, front.URL+"/mcp/demo", nil, nil)
		res, err := sDemo.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "ok"}})
		if err != nil || res.IsError {
			t.Fatalf("unauthenticated /mcp/demo failed: %v %+v", err, res)
		}

		sseClient := mcp.NewClient(&mcp.Implementation{Name: "auth-sse", Version: "1"}, nil)
		sseSession, err := sseClient.Connect(context.Background(), &mcp.SSEClientTransport{
			Endpoint:   front.URL + "/sse",
			HTTPClient: authHTTPClient("Bearer"),
		}, nil)
		if err != nil {
			t.Fatalf("authenticated SSE connect failed: %v", err)
		}
		t.Cleanup(func() { _ = sseSession.Close() })
		assertEchoTool(t, sseSession, "authenticated-sse")
	})
}

func TestNewHandlerOptionsValidationAndCORS(t *testing.T) {
	m := backend.NewManager(config.Config{MCPServers: map[string]config.ServerConfig{}}, nil)

	invalidCases := []struct {
		name string
		opts Options
	}{
		{name: "root mcp path", opts: Options{MCPPath: "/"}},
		{name: "slash-only mcp path", opts: Options{MCPPath: "//"}},
		{name: "relative mcp path", opts: Options{MCPPath: "mcp"}},
		{name: "mcp equals sse", opts: Options{SSEPath: "/mcp", MCPPath: "/mcp"}},
		{name: "health collides exact mcp path", opts: Options{MCPPath: "/mcp", HealthEndpoints: []string{"/mcp"}}},
		{name: "health collides sub mcp path", opts: Options{MCPPath: "/mcp", HealthEndpoints: []string{"/mcp/health"}}},
		{name: "invalid auth scope", opts: Options{AuthToken: "tok", AuthScope: "admin"}},
		{name: "negative session timeout", opts: Options{SessionTimeout: -time.Second}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewHandler(m, tc.opts); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	h, err := NewHandler(m, Options{MCPPath: "/mcp/"})
	if err != nil {
		t.Fatalf("unexpected error normalizing trailing slash: %v", err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodOptions, srv.URL+"/mcp", nil)
	req.Header.Set("Origin", "https://example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS /mcp status = %d, want 204", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Access-Control-Allow-Methods"), "DELETE") {
		t.Fatalf("Allow-Methods missing DELETE: %q", resp.Header.Get("Access-Control-Allow-Methods"))
	}
	if !strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "MCP-Protocol-Version") {
		t.Fatalf("Allow-Headers missing MCP-Protocol-Version: %q", resp.Header.Get("Access-Control-Allow-Headers"))
	}
	if !strings.Contains(resp.Header.Get("Access-Control-Expose-Headers"), "MCP-Protocol-Version") {
		t.Fatalf("Expose-Headers missing MCP-Protocol-Version: %q", resp.Header.Get("Access-Control-Expose-Headers"))
	}
}
