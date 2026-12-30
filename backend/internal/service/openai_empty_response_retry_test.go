package service

import (
	"bytes"
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

const emptyAstraFailure = `data: {"type":"response.failed","sequence_number":14,"response":{"status":"failed","error":{"code":"server_error","message":"Empty response received. Please retry."}}}` + "\n\n"
const emptyAstraPrelude = `data: {"type":"response.created","response":{"id":"resp_discard"}}` + "\n\n" +
	`data: {"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":""}]}}` + "\n\n"

type emptyResponseProbe struct {
	*openAIResetRetryUpstream
	accounts []int64
}

func (p *emptyResponseProbe) Do(req *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	p.accounts = append(p.accounts, accountID)
	return p.openAIResetRetryUpstream.Do(req, proxy, accountID, concurrency)
}
func (p *emptyResponseProbe) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return p.Do(req, proxy, accountID, concurrency)
}

func TestOpenAIEmptyResponseSameAccount(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		attempts            int
		status              int
		success             bool
	}{
		{"private_reasoning", `data: {"type":"response.output_item.done","item":{"type":"reasoning","summary":[],"encrypted_content":"opaque"}}` + "\n\n" + emptyAstraFailure, openAIResetRetryCompletedStream, 2, 0, true},
		{"visible_summary", `data: {"type":"response.output_item.done","item":{"type":"reasoning","summary":[{"type":"summary_text","text":"progress"}]}}` + "\n\n" + emptyAstraFailure, "", 1, 0, false},
		{"keepalive", `event: keepalive` + "\n" + `data: {"type":"keepalive"}` + "\n\n" + emptyAstraFailure, openAIResetRetryCompletedStream, 2, 0, true},
		{"recover", emptyAstraPrelude + emptyAstraFailure, openAIResetRetryCompletedStream, 2, 0, true},
		{"exhausted", emptyAstraFailure, emptyAstraFailure, 2, 0, false},
		{"rate_limit", emptyAstraFailure, "", 2, 429, false},
		{"disconnect", emptyAstraFailure, "", 2, -1, false},
		{"text", `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n" + emptyAstraFailure, "", 1, 0, false},
		{"tool", `data: {"type":"response.output_item.added","item":{"type":"function_call","arguments":"","name":"act"}}` + "\n\n" + emptyAstraFailure, "", 1, 0, false},
		{"billed", strings.Replace(emptyAstraFailure, `"status":`, `"usage":{"input_tokens":5,"output_tokens":0},"status":`, 1), "", 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second := openAIResetRetryStreamResponse("ok", io.NopCloser(strings.NewReader(tc.second)))
			u := &openAIResetRetryUpstream{responses: []*http.Response{openAIResetRetryStreamResponse("discard", io.NopCloser(strings.NewReader(tc.first))), second}}
			if tc.status < 0 {
				u.errors = []error{nil, syscall.ECONNRESET}
			} else if tc.status > 0 {
				second.StatusCode = tc.status
				second.Body = io.NopCloser(strings.NewReader(`{"error":{"message":"rate limit"}}`))
			}
			probe := &emptyResponseProbe{openAIResetRetryUpstream: u}
			c, rec, body, svc := newOpenAIResetRetryForward(t, probe, nil)
			body = bytes.ReplaceAll(body, []byte("gpt-5.5"), []byte("gpt-6.3-astra"))
			account := newOpenAIResetRetryAccount()
			account.Type = AccountTypeAPIKey
			account.Credentials = map[string]any{"api_key": "mock"}
			result, err := svc.Forward(c.Request.Context(), c, account, body)
			require.Len(t, u.requests, tc.attempts)
			if tc.attempts == 2 {
				require.Equal(t, []int64{account.ID, account.ID}, probe.accounts)
				require.Equal(t, u.bodies[0], u.bodies[1])
				require.Equal(t, u.requests[0].URL, u.requests[1].URL)
				require.Equal(t, u.requests[0].Header.Get("Authorization"), u.requests[1].Header.Get("Authorization"))
				require.NotContains(t, rec.Body.String(), "resp_discard")
				require.NotContains(t, rec.Body.String(), "opaque")
			}
			if tc.success {
				require.NoError(t, err)
				require.Equal(t, 2, result.Usage.OutputTokens)
				require.Equal(t, "ok", result.RequestID)
				if tc.name != "keepalive" {
					require.Equal(t, "ok", rec.Header().Get("X-Request-Id"))
				}
				require.Contains(t, rec.Body.String(), "response.completed")
				require.NotContains(t, rec.Body.String(), "response.failed")
			} else {
				require.Error(t, err)
				var f *UpstreamFailoverError
				if errors.As(err, &f) {
					require.False(t, f.ShouldRetryNextAccount())
				}
				if tc.status == 0 {
					require.Equal(t, 1, strings.Count(rec.Body.String(), "Empty response received."))
				}
			}
		})
	}
}

func TestOpenAIEmptyResponseFilteredAlternateStopsAfterOneAttempt(t *testing.T) {
	u := &openAIResetRetryUpstream{responses: []*http.Response{
		openAIResetRetryStreamResponse("empty", io.NopCloser(strings.NewReader(emptyAstraFailure))),
		openAIResetRetryStreamResponse("unexpected", io.NopCloser(strings.NewReader(openAIResetRetryCompletedStream))),
	}}
	probe := &emptyResponseProbe{openAIResetRetryUpstream: u}
	c, rec, body, svc := newOpenAIResetRetryForward(t, probe, nil)
	body = bytes.ReplaceAll(body, []byte("gpt-5.5"), []byte("gpt-6.3-astra"))
	account := newOpenAIResetRetryAccount()
	account.Type = AccountTypeAPIKey
	account.Credentials = map[string]any{"api_key": "mock", "base_url": "https://alternate.example", "pool_mode": true}
	svc.cfg.Gateway.OpenAIRequestFilteredHosts = []string{"alternate.example"}
	ctx := WithOpenAIRequestFilteredFailover(c.Request.Context(), true)
	_, err := svc.Forward(ctx, c, account, body)
	require.Error(t, err)
	require.Equal(t, []int64{account.ID}, probe.accounts)
	require.Contains(t, rec.Body.String(), "Empty response received.")
	require.NotContains(t, rec.Body.String(), "response.completed")
}
