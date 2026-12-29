//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// The 429 body account 82 got from its relay on 2026-12-29: no reason, no reset time.
const antigravityRelayBare429Body = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`

type antigravityAPIKey429RepoStub struct {
	rateLimit429AccountRepoStub
	ifLaterCalls int
}

func (r *antigravityAPIKey429RepoStub) SetRateLimitedIfLater(_ context.Context, id int64, resetAt time.Time) error {
	r.ifLaterCalls++
	r.lastRateLimitID = id
	r.lastRateLimitReset = resetAt
	return nil
}

func antigravityRelayAccount(id int64) *Account {
	return &Account{
		ID:       id,
		Platform: PlatformAntigravity,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "http://relay.example.com:8080/antigravity",
		},
	}
}

func TestHandleGeminiUpstreamError_AntigravityAPIKeyNoPSTMidnight(t *testing.T) {
	tests := []struct {
		name string
		body string
		wait time.Duration
	}{
		{name: "bare_resource_exhausted", body: antigravityRelayBare429Body, wait: time.Minute},
		{name: "relay_wrapped_message", body: `{"error":{"code":429,"message":"Upstream rate limit exceeded, please retry later","status":"RESOURCE_EXHAUSTED"}}`, wait: time.Minute},
		{name: "daily_quota_message_is_not_pst_midnight", body: `{"error":{"code":429,"message":"Quota exceeded for requests per day"}}`, wait: time.Minute},
		{name: "explicit_retry_delay_respected", body: `{"error":{"code":429,"message":"rate limit","details":[{"metadata":{"quotaResetDelay":"42s"}}]}}`, wait: 42 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &antigravityAPIKey429RepoStub{}
			svc := &GeminiMessagesCompatService{
				accountRepo:      repo,
				rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil),
			}
			account := antigravityRelayAccount(82)

			before := time.Now()
			svc.handleGeminiUpstreamError(context.Background(), account, http.StatusTooManyRequests, http.Header{}, []byte(tt.body))

			require.Equal(t, 1, repo.ifLaterCalls, "应使用只延长不缩短的写入")
			require.Zero(t, repo.rateLimitCalls)
			require.Equal(t, int64(82), repo.lastRateLimitID)
			require.WithinDuration(t, before.Add(tt.wait), repo.lastRateLimitReset, 2*time.Second)
			require.True(t, repo.lastRateLimitReset.Before(before.Add(31*time.Minute)), "不应锁到 PST 午夜")
		})
	}
}

func TestHandleGeminiUpstreamError_AntigravityAPIKeyFallsBackToSetRateLimited(t *testing.T) {
	repo := &rateLimit429AccountRepoStub{}
	svc := &GeminiMessagesCompatService{accountRepo: repo}

	before := time.Now()
	svc.handleGeminiUpstreamError(context.Background(), antigravityRelayAccount(84), http.StatusTooManyRequests, http.Header{}, []byte(antigravityRelayBare429Body))

	require.Equal(t, 1, repo.rateLimitCalls)
	require.WithinDuration(t, before.Add(time.Minute), repo.lastRateLimitReset, 2*time.Second)
}

func TestHandleGeminiUpstreamError_AntigravityAPIKeyPoolModeSkips(t *testing.T) {
	repo := &antigravityAPIKey429RepoStub{}
	svc := &GeminiMessagesCompatService{accountRepo: repo}
	account := antigravityRelayAccount(85)
	account.Credentials["pool_mode"] = true

	svc.handleGeminiUpstreamError(context.Background(), account, http.StatusTooManyRequests, http.Header{}, []byte(antigravityRelayBare429Body))

	require.Zero(t, repo.ifLaterCalls)
	require.Zero(t, repo.rateLimitCalls)
}

func TestAntigravityAPIKey429Cooldown_Escalation(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }

	tests := []struct {
		name      string
		limitedAt *time.Time
		resetAt   *time.Time
		want      time.Duration
	}{
		{name: "never_limited", want: time.Minute},
		{name: "previous_limit_long_ago", limitedAt: at(-2 * time.Hour), resetAt: at(-2*time.Hour + time.Minute), want: time.Minute},
		{name: "just_outside_window", limitedAt: at(-7 * time.Minute), resetAt: at(-6 * time.Minute), want: time.Minute},
		{name: "after_1m_step", limitedAt: at(-90 * time.Second), resetAt: at(-30 * time.Second), want: 5 * time.Minute},
		{name: "after_5m_step", limitedAt: at(-6 * time.Minute), resetAt: at(-time.Minute), want: 30 * time.Minute},
		{name: "capped_at_30m", limitedAt: at(-31 * time.Minute), resetAt: at(-time.Minute), want: 30 * time.Minute},
		{name: "legacy_pst_midnight_lock_caps", limitedAt: at(-5 * time.Hour), resetAt: at(-time.Minute), want: 30 * time.Minute},
		{name: "short_explicit_delay_starts_at_1m", limitedAt: at(-10 * time.Second), resetAt: at(-5 * time.Second), want: time.Minute},
		{name: "write_delay_tolerated", limitedAt: at(-61*time.Second - 500*time.Millisecond), resetAt: at(-500 * time.Millisecond), want: 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			account := antigravityRelayAccount(1)
			account.RateLimitedAt = tt.limitedAt
			account.RateLimitResetAt = tt.resetAt
			require.Equal(t, tt.want, antigravityAPIKey429Cooldown(account, now))
		})
	}
}

// Real AI Studio API keys and Antigravity OAuth accounts keep their existing handling.
func TestHandleGeminiUpstreamError_AntigravityRelayRuleScope(t *testing.T) {
	t.Run("ai_studio_api_key_still_pst_midnight", func(t *testing.T) {
		repo := &antigravityAPIKey429RepoStub{}
		svc := &GeminiMessagesCompatService{accountRepo: repo}
		account := &Account{ID: 90, Platform: PlatformGemini, Type: AccountTypeAPIKey}

		svc.handleGeminiUpstreamError(context.Background(), account, http.StatusTooManyRequests, http.Header{}, []byte(antigravityRelayBare429Body))

		require.Equal(t, 1, repo.rateLimitCalls)
		require.Zero(t, repo.ifLaterCalls)
		require.WithinDuration(t, time.Unix(*nextGeminiDailyResetUnix(), 0), repo.lastRateLimitReset, 5*time.Second)
	})
	t.Run("antigravity_oauth_not_matched", func(t *testing.T) {
		require.False(t, (&Account{Platform: PlatformAntigravity, Type: AccountTypeOAuth}).IsAntigravityAPIKeyRelay())
		require.False(t, (&Account{Platform: PlatformGemini, Type: AccountTypeAPIKey}).IsAntigravityAPIKeyRelay())
		require.False(t, (*Account)(nil).IsAntigravityAPIKeyRelay())
		require.True(t, antigravityRelayAccount(1).IsAntigravityAPIKeyRelay())
	})
}
