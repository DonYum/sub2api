package service

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func contentRefusalTestContext() *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Set("anthropic_passthrough", true)
	return c
}

func contentRefusalSSE(category string) string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_c","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":` + category + `,"explanation":"The selected model cannot continue this conversation."}},"usage":{"output_tokens":1}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
}

func TestAnthropicPassthroughStream_ContentRefusalMarksCategory(t *testing.T) {
	c := contentRefusalTestContext()
	_, err := newAnthropicEmptyFailoverService().handleStreamingResponseAnthropicAPIKeyPassthrough(
		context.Background(), anthropicSSEResponse(contentRefusalSSE(`"REASONING_EXTRACTION"`)), c, &Account{ID: 71, Name: "kiro-US-2", Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5",
	)
	require.NoError(t, err)
	require.Equal(t, "REASONING_EXTRACTION", takeAnthropicContentRefusal(c))
	require.Empty(t, takeAnthropicContentRefusal(c), "take must clear the mark so a retry is not recorded twice")
}

func TestAnthropicPassthroughStream_AccountRestrictionDoesNotMarkCategory(t *testing.T) {
	c := contentRefusalTestContext()
	_, err := newAnthropicEmptyFailoverService().handleStreamingResponseAnthropicAPIKeyPassthrough(
		context.Background(), anthropicSSEResponse(contentRefusalSSE(`null`)), c, &Account{ID: 64, Name: "kiro-US-1", Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5",
	)
	require.Error(t, err)
	require.Empty(t, takeAnthropicContentRefusal(c))
}

func TestAnthropicNonStreaming_ContentRefusalMarksCategory(t *testing.T) {
	c := contentRefusalTestContext()
	body := `{"id":"msg_c","type":"message","role":"assistant","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"CYBER","explanation":"The selected model cannot continue this conversation."},"usage":{"input_tokens":3,"output_tokens":1}}`
	_, err := newAnthropicEmptyFailoverService().handleNonStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), anthropicJSONResponse(body), c, &Account{ID: 72, Platform: PlatformAnthropic})
	require.NoError(t, err)
	require.Equal(t, "CYBER", takeAnthropicContentRefusal(c))
}

func TestRecordAnthropicContentRefusal_WritesLastTurns(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileUsageUserInputStore(dir)
	require.NoError(t, err)
	prev := getUsageUserInputStore()
	RegisterUsageUserInputStore(store)
	t.Cleanup(func() { RegisterUsageUserInputStore(prev) })

	c := contentRefusalTestContext()
	c.Set("api_key", &APIKey{ID: 233, UserID: 2})
	c.Set(anthropicContentRefusalContextKey, "BIO")
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "req-1")
	body := []byte(`{"model":"claude-opus-5-5","metadata":{"user_id":"user_abc_session_s1"},"system":"You are a helpful assistant.","messages":[
		{"role":"user","content":"first turn, should be dropped"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"abcd"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls pdb"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"protein.pdb password=hunter2secret"}]}]},
		{"role":"user","content":[{"type":"text","text":"继续"},{"type":"image","source":{}}]}
	]}`)

	recordAnthropicContentRefusalIfAny(ctx, c, &Account{ID: 71, Name: "kiro-US-2"}, "claude-opus-5-5", body)
	recordAnthropicContentRefusalIfAny(ctx, c, &Account{ID: 72, Name: "kiro-US-3"}, "claude-opus-5-5", body)

	lines := readContentRefusalLines(t, dir)
	require.Len(t, lines, 1, "second call has no mark and must not write")
	got := lines[0]
	require.Equal(t, "client:req-1", got.RequestID)
	require.Equal(t, int64(233), got.APIKeyID)
	require.Equal(t, int64(2), got.UserID)
	require.Equal(t, int64(71), got.AccountID)
	require.Equal(t, "BIO", got.Category)
	require.Equal(t, "user_abc_session_s1", got.Session)
	require.False(t, got.Internal)
	require.Len(t, got.Turns, 3)
	require.Equal(t, "assistant", got.Turns[0].Role)
	require.Contains(t, got.Turns[0].Text, "[thinking 4 chars]")
	require.Contains(t, got.Turns[0].Text, `[tool_use Bash] {"command":"ls pdb"}`)
	require.Contains(t, got.Turns[1].Text, "[tool_result] protein.pdb")
	require.NotContains(t, got.Turns[1].Text, "hunter2secret")
	require.Equal(t, "继续\n[image]", got.Turns[2].Text)
}

func TestRecordAnthropicContentRefusal_InternalTrafficOmitsContent(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileUsageUserInputStore(dir)
	require.NoError(t, err)
	prev := getUsageUserInputStore()
	RegisterUsageUserInputStore(store)
	t.Cleanup(func() { RegisterUsageUserInputStore(prev) })

	c := contentRefusalTestContext()
	c.Set(anthropicContentRefusalContextKey, "REASONING_EXTRACTION")
	body := []byte(`{"system":"You are \"@x\", an AI agent in Raft.","messages":[{"role":"user","content":"secret plan"}]}`)
	recordAnthropicContentRefusalIfAny(context.Background(), c, &Account{ID: 73}, "claude-opus-5-5", body)

	lines := readContentRefusalLines(t, dir)
	require.Len(t, lines, 1)
	require.True(t, lines[0].Internal)
	require.Empty(t, lines[0].Turns)
}

func TestFileUsageUserInputStore_CleanupRemovesOldContentRefusalFiles(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileUsageUserInputStore(dir)
	require.NoError(t, err)
	old := filepath.Join(dir, contentRefusalFilePrefix+"2020-01-01"+usageUserInputFileSuffix)
	keep := filepath.Join(dir, contentRefusalFilePrefix+"2999-01-01"+usageUserInputFileSuffix)
	require.NoError(t, os.WriteFile(old, []byte("{}\n"), 0o600))
	require.NoError(t, os.WriteFile(keep, []byte("{}\n"), 0o600))

	removed, err := store.CleanupExpiredUsageUserInputs(context.Background(), time.Now())
	require.NoError(t, err)
	require.Equal(t, int64(1), removed)
	require.NoFileExists(t, old)
	require.FileExists(t, keep)
}

func readContentRefusalLines(t *testing.T, dir string) []contentRefusalFileLine {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, contentRefusalFilePrefix+"*"+usageUserInputFileSuffix))
	require.NoError(t, err)
	var out []contentRefusalFileLine
	for _, m := range matches {
		f, err := os.Open(m)
		require.NoError(t, err)
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var line contentRefusalFileLine
			require.NoError(t, json.Unmarshal(sc.Bytes(), &line))
			out = append(out, line)
		}
		require.NoError(t, f.Close())
	}
	return out
}
