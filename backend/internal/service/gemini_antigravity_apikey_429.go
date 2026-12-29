package service

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

// antigravityAPIKey429CooldownSteps are the account cooldowns for a 429 from
// an Antigravity apikey account that names no reset time. Such an account
// relays to another gateway (another sub2api's /antigravity endpoint), whose
// own Google account usually recovers within a minute. The AI Studio rule of
// cooling until PST midnight locked a single-account group for hours after one
// short upstream throttle (2026-12-29: accounts 82 and 84).
var antigravityAPIKey429CooldownSteps = []time.Duration{
	time.Minute,
	5 * time.Minute,
	30 * time.Minute,
}

// antigravityAPIKey429EscalationWindow is how soon after the previous cooldown
// ended a new 429 must arrive to count as the same outage and move to the next
// step. A 429 arriving later starts again from the first step.
const antigravityAPIKey429EscalationWindow = 5 * time.Minute

// IsAntigravityAPIKeyRelay reports an Antigravity account that holds an API key
// for another gateway rather than a Google OAuth credential.
func (a *Account) IsAntigravityAPIKeyRelay() bool {
	return a != nil && a.Platform == PlatformAntigravity && a.Type == AccountTypeAPIKey
}

// antigravityAPIKey429Cooldown picks the cooldown step from the account's last
// recorded rate limit. A 429 within the escalation window after that limit
// ended means the upstream is still out, so the cooldown grows; otherwise it
// starts from the shortest step.
func antigravityAPIKey429Cooldown(account *Account, now time.Time) time.Duration {
	steps := antigravityAPIKey429CooldownSteps
	if account == nil || account.RateLimitedAt == nil || account.RateLimitResetAt == nil {
		return steps[0]
	}
	if now.Sub(*account.RateLimitResetAt) > antigravityAPIKey429EscalationWindow {
		return steps[0]
	}
	previous := account.RateLimitResetAt.Sub(*account.RateLimitedAt)
	for _, step := range steps {
		// Allow for the gap between the 429 and the database write.
		if step > previous+time.Second {
			return step
		}
	}
	return steps[len(steps)-1]
}

// handleAntigravityAPIKey429 handles a 429 from an Antigravity apikey account.
// An explicit retry delay in the response is honored; otherwise the account is
// cooled by antigravityAPIKey429Cooldown. A daily-quota message from the relay
// is not turned into a PST-midnight lock: it describes one of the relay's
// accounts, and the relay may serve the next request from another one.
func (s *GeminiMessagesCompatService) handleAntigravityAPIKey429(ctx context.Context, account *Account, body []byte) {
	now := time.Now()
	var resetTime time.Time
	if resetAt := parseGeminiRetryDelayResetTime(body); resetAt != nil {
		resetTime = time.Unix(*resetAt, 0)
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (Antigravity API Key) rate limited until %v (upstream retry delay)", account.ID, resetTime)
	} else {
		cooldown := antigravityAPIKey429Cooldown(account, now)
		resetTime = now.Add(cooldown)
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (Antigravity API Key) rate limited, cooldown=%v", account.ID, cooldown)
	}
	// A concurrent request may already have written a longer cooldown; do not shorten it.
	if extender, ok := s.accountRepo.(ollamaCloudUsageRateLimitExtender); ok {
		_ = extender.SetRateLimitedIfLater(ctx, account.ID, resetTime)
		return
	}
	_ = s.accountRepo.SetRateLimited(ctx, account.ID, resetTime)
}
