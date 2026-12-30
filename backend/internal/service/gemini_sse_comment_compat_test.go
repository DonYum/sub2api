package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGeminiClientRejectsSSEComments(t *testing.T) {
	cases := []struct {
		name string
		hint string
		want bool
	}{
		{"go-genai (Antigravity CLI)", "google-genai-sdk/1.71.0 gl-go/go1.28-20260721-RC03 cl/951519500 +3ebc191975 X:fieldtrack,boringcrypto", true},
		{"python-genai", "google-genai-sdk/1.20.0 gl-python/3.12.4", true},
		{"js-genai 1.9.0 stalls on comments", "google-genai-sdk/1.9.0 gl-node/22.3.0", true},
		{"js-genai 1.30.0 (Gemini CLI 0.68)", "google-genai-sdk/1.30.0 gl-node/v24.22.3", true},
		{"js-genai 1.31.0", "google-genai-sdk/1.31.0 gl-node/v24.22.3", true},
		{"js-genai 1.32.0 tolerates comments", "google-genai-sdk/1.32.0 gl-node/v24.22.3", false},
		{"js-genai 1.52.0", "google-genai-sdk/1.52.0 gl-node/v22.3.0", false},
		{"js-genai 3.6.0", "google-genai-sdk/3.6.0 gl-node/v24.22.3", false},
		{"js-genai unparsable version", "google-genai-sdk/dev gl-node/v24.22.3", false},
		{"gemini-cli user agent alone", "GeminiCLI/0.60.0 (darwin; arm64)", false},
		{"curl", "curl/8.7.1", false},
		{"empty", "", false},
		{"case-insensitive", "Google-GenAI-SDK/1.0.0 GL-Go/go1.27", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, geminiClientRejectsSSEComments(tc.hint))
		})
	}
}

func TestDownstreamRejectsSSECommentsReadsBothHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent", nil)
	require.False(t, downstreamRejectsSSEComments(c))

	c.Request.Header.Set("X-Goog-Api-Client", "google-genai-sdk/1.71.0 gl-go/go1.28")
	require.True(t, downstreamRejectsSSEComments(c))

	c.Request.Header.Del("X-Goog-Api-Client")
	c.Request.Header.Set("User-Agent", "google-genai-sdk/1.71.0 gl-go/go1.28")
	require.True(t, downstreamRejectsSSEComments(c))

	// Gemini CLI: the User-Agent names the CLI, the SDK version is only in X-Goog-Api-Client.
	c.Request.Header.Set("User-Agent", "GeminiCLI-tui/0.68.0/gemini-4-argon-high (linux; x64; terminal)")
	c.Request.Header.Set("X-Goog-Api-Client", "google-genai-sdk/1.30.0 gl-node/v24.22.3")
	require.True(t, downstreamRejectsSSEComments(c))

	require.False(t, downstreamRejectsSSEComments(nil))
}

// runAntigravityGeminiStreamWithIdle 起一条上游流：先发一个 data 事件，然后空闲 idle 时长再关闭，
// 返回写给下游的全部字节。用来观察空闲期间网关是否发了 ":\n\n" 心跳。
func runAntigravityGeminiStreamWithIdle(t *testing.T, userAgent string, idle time.Duration) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(
		config.GatewayConfig{MaxLineSize: defaultMaxLineSize, StreamKeepaliveInterval: 1},
		nil,
	)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent", nil)
	if userAgent != "" {
		c.Request.Header.Set("User-Agent", userAgent)
	}
	reader, writer := io.Pipe()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: reader}
	done := make(chan error, 1)
	go func() {
		_, err := svc.handleGeminiStreamingResponse(c, resp, time.Now())
		done <- err
	}()
	_, err := io.WriteString(
		writer,
		`data: {"response":{"responseId":"resp_1","candidates":[{"content":{"parts":[{"text":"partial"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":1}}}`+"\n\n",
	)
	require.NoError(t, err)
	time.Sleep(idle)
	require.NoError(t, writer.Close())
	require.NoError(t, <-done)
	require.NoError(t, reader.Close())
	return recorder.Body.String()
}

func TestAntigravityGeminiStreamKeepsCommentKeepaliveForOrdinaryClients(t *testing.T) {
	// The keepalive interval is configured in whole seconds. Leave enough idle
	// time for the first data event to be processed before the ticker fires;
	// otherwise a busy CI runner can consume the first tick too early and close
	// the stream before any heartbeat is written.
	out := runAntigravityGeminiStreamWithIdle(t, "curl/8.7.1", 2200*time.Millisecond)
	require.Contains(t, out, ":\n\n", "ordinary clients should still get the idle keepalive")
	require.Contains(t, out, `"text":"partial"`)
}

func TestAntigravityGeminiStreamSkipsCommentKeepaliveForGoGenai(t *testing.T) {
	out := runAntigravityGeminiStreamWithIdle(t, "google-genai-sdk/1.71.0 gl-go/go1.28-20260721-RC03", 1200*time.Millisecond)
	require.Contains(t, out, `"text":"partial"`)
	for _, event := range strings.Split(out, "\n\n") {
		require.False(t, strings.HasPrefix(event, ":"), "go-genai must never receive an SSE comment event, got %q", event)
	}
}

func TestAntigravityGeminiStreamSkipsCommentKeepaliveForOldJSGenai(t *testing.T) {
	out := runAntigravityGeminiStreamWithIdle(t, "google-genai-sdk/1.30.0 gl-node/v24.22.3", 1200*time.Millisecond)
	require.Contains(t, out, `"text":"partial"`)
	for _, event := range strings.Split(out, "\n\n") {
		require.False(t, strings.HasPrefix(event, ":"), "js-genai < 1.32 must never receive an SSE comment event, got %q", event)
	}
}

func runGeminiNativeStream(t *testing.T, headers map[string]string, rawBody string, isOAuth bool) (string, *geminiNativeStreamResult) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc := &GeminiMessagesCompatService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
		},
	}
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/antigravity/v1beta/models/gemini-4-carbon:streamGenerateContent?alt=sse", nil)
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(rawBody)),
	}
	res, err := svc.handleNativeStreamingResponse(c, resp, time.Now(), isOAuth, &Account{ID: 80, Platform: PlatformAntigravity, Type: AccountTypeAPIKey}, "req-native-sse", nil)
	require.NoError(t, err)
	return recorder.Body.String(), res
}

func TestGeminiNativeStreamStripsSSECommentsForGoGenai(t *testing.T) {
	upstream := ":\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"part1"}]}}]}` + "\n\n" +
		":\n\n" +
		": keep-alive\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"part2"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":34}}` + "\n\n" +
		":"

	out, res := runGeminiNativeStream(t, map[string]string{
		"User-Agent": "google-genai-sdk/1.85.0 gl-go/go1.28-20261211-RC00",
	}, upstream, false)

	want := `data: {"candidates":[{"content":{"parts":[{"text":"part1"}]}}]}` + "\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"part2"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":34}}` + "\n\n"
	require.Equal(t, want, out)
	require.True(t, res.finished)
	require.Equal(t, 12, res.usage.InputTokens)
	require.Equal(t, 34, res.usage.OutputTokens)
}

func TestGeminiNativeStreamStripsSSECommentsForOldJSGenaiViaApiClientHeader(t *testing.T) {
	upstream := `data: {"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}` + "\n\n:\n\n"
	out, _ := runGeminiNativeStream(t, map[string]string{
		"User-Agent":        "GeminiCLI-tui/0.68.0/gemini-4-argon-high (linux; x64; terminal)",
		"X-Goog-Api-Client": "google-genai-sdk/1.30.0 gl-node/v24.22.3",
	}, upstream, false)

	require.Equal(t, `data: {"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`+"\n\n", out)
}

func TestGeminiNativeStreamPreservesEventSeparatorWhenCommentPrecedesBlankLine(t *testing.T) {
	upstream := `data: {"candidates":[{"content":{"parts":[{"text":"a"}]}}]}` + "\n:\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"b"}]}}]}` + "\n\n"
	out, _ := runGeminiNativeStream(t, map[string]string{
		"User-Agent": "google-genai-sdk/1.85.0 gl-go/go1.28",
	}, upstream, false)

	want := `data: {"candidates":[{"content":{"parts":[{"text":"a"}]}}]}` + "\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"b"}]}}]}` + "\n\n"
	require.Equal(t, want, out)
}

func TestGeminiNativeStreamKeepsSSECommentsForOrdinaryClients(t *testing.T) {
	upstream := `data: {"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}` + "\n\n:\n\n"
	out, _ := runGeminiNativeStream(t, map[string]string{
		"User-Agent": "curl/8.7.1",
	}, upstream, false)

	require.Equal(t, upstream, out)
}

func TestGeminiNativeStreamPreservesNonSSEFallbackBodyForGoGenai(t *testing.T) {
	upstream := `{"error":{"code":500,"message":"upstream failed"}}`
	out, _ := runGeminiNativeStream(t, map[string]string{
		"User-Agent": "google-genai-sdk/1.85.0 gl-go/go1.28",
	}, upstream, false)

	require.Equal(t, upstream, out)
}

func TestForwardGeminiClientHintHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/antigravity/v1beta/models/gemini-4-carbon:streamGenerateContent", nil)
	c.Request.Header.Set("User-Agent", "google-genai-sdk/1.85.0 gl-go/go1.28")
	c.Request.Header.Set("X-Goog-Api-Client", "google-genai-sdk/1.30.0 gl-node/v24.22.3")

	upstreamReq, err := http.NewRequest(http.MethodPost, "http://upstream.test/v1beta/models/gemini-4-carbon:streamGenerateContent?alt=sse", nil)
	require.NoError(t, err)

	forwardGeminiClientHintHeaders(c, upstreamReq)
	require.Equal(t, "google-genai-sdk/1.85.0 gl-go/go1.28", upstreamReq.Header.Get("User-Agent"))
	require.Equal(t, "google-genai-sdk/1.30.0 gl-node/v24.22.3", upstreamReq.Header.Get("X-Goog-Api-Client"))
}

func TestGeminiForwardNativeAPIKeyForwardsClientHintsAndStripsSSEComments(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstreamBody := `data: {"candidates":[{"content":{"parts":[{"text":"part1"}]}}]}` + "\n\n" +
		":\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"part2"}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":7}}` + "\n\n"
	upstreamStub := &geminiCompatHTTPUpstreamStub{
		response: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader(upstreamBody)),
		},
	}
	svc := &GeminiMessagesCompatService{
		httpUpstream: upstreamStub,
		cfg: &config.Config{
			Security: config.SecurityConfig{
				URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true},
			},
		},
	}

	c, rec := newAntigravityCompatContext(http.MethodPost, "/antigravity/v1beta/models/gemini-4-carbon:streamGenerateContent?alt=sse", nil)
	c.Request.Header.Set("User-Agent", "google-genai-sdk/1.85.0 gl-go/go1.28-20261211-RC00")
	c.Request.Header.Set("X-Goog-Api-Client", "gl-go/go1.28")

	account := &Account{
		ID:       80,
		Name:     "Antigravity",
		Platform: PlatformAntigravity,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "upstream-key",
			"base_url": "http://example.com:8080",
		},
	}

	res, err := svc.ForwardNative(context.Background(), c, account, "gemini-4-carbon", "streamGenerateContent", true, []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, upstreamStub.lastReq)
	require.Equal(t, "google-genai-sdk/1.85.0 gl-go/go1.28-20261211-RC00", upstreamStub.lastReq.Header.Get("User-Agent"))
	require.Equal(t, "gl-go/go1.28", upstreamStub.lastReq.Header.Get("X-Goog-Api-Client"))

	want := `data: {"candidates":[{"content":{"parts":[{"text":"part1"}]}}]}` + "\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"part2"}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":7}}` + "\n\n"
	require.Equal(t, want, rec.Body.String())
	require.Equal(t, 5, res.Usage.InputTokens)
	require.Equal(t, 7, res.Usage.OutputTokens)
}
