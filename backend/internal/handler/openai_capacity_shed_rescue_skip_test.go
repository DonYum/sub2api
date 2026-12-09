//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// rescueSkipSchedulerCache 选号快照给出便宜版本；槽位终检读到的最新账号可以
// 换成更新、更贵的版本，用来在「选中之后、转发之前」触发利润否决重选。
type rescueSkipSchedulerCache struct {
	fakeSchedulerCache
	mu     sync.Mutex
	latest map[int64]*service.Account
	armed  map[int64]bool
}

func (f *rescueSkipSchedulerCache) GetAccount(ctx context.Context, id int64) (*service.Account, error) {
	f.mu.Lock()
	acc, ok := f.latest[id]
	armed := f.armed[id]
	f.mu.Unlock()
	if ok && armed {
		return acc, nil
	}
	return f.fakeSchedulerCache.GetAccount(ctx, id)
}

// rescueSkipConcurrencyCache 在账号拿到并发槽后才让快照返回更贵的版本：
// 选号阶段看到的是便宜账号，只有槽位终检会否决它。
type rescueSkipConcurrencyCache struct {
	fakeConcurrencyCache
	scheduler *rescueSkipSchedulerCache
}

func (c *rescueSkipConcurrencyCache) AcquireAccountSlot(_ context.Context, accountID int64, _ int, _ string) (bool, error) {
	c.scheduler.mu.Lock()
	if _, ok := c.scheduler.latest[accountID]; ok {
		c.scheduler.armed[accountID] = true
	}
	c.scheduler.mu.Unlock()
	return true, nil
}

type rescueSkipUpstream struct {
	service.HTTPUpstream
	mu       sync.Mutex
	calls    []int64
	shedIDs  map[int64]bool
	errorIDs map[int64]bool
}

func (u *rescueSkipUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.calls = append(u.calls, accountID)
	shed, fail := u.shedIDs[accountID], u.errorIDs[accountID]
	u.mu.Unlock()
	switch {
	case shed:
		body := "event: response.failed\n" +
			`data: {"type":"response.failed","response":{"id":"resp_shed","status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}}` + "\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	case fail:
		return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"temporary upstream failure"}}`))}, nil
	}
	body := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_chained","model":"gpt-5.6-sol","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func (u *rescueSkipUpstream) snapshot() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.calls...)
}

// 熔断生效后的一次救援：救援标记必须留到真正转发的账号上。中间被跳过重选的
// 候选（这里是槽位终检的利润否决）不能消费它，否则真正的救援账号失败后会
// 按普通 failover 继续换号，突破 #142 的一次救援上限。
func TestOpenAIResponses_CapacityShedRescueSurvivesSkippedCandidate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(4301)
	cheap := 0.3
	expensive := 0.9
	oauth := func(id int64, priority int) service.Account {
		return service.Account{
			ID: id, Name: "oauth", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
			Status: service.StatusActive, Schedulable: true, Priority: priority, Concurrency: 4,
			RateMultiplier: &cheap, UpdatedAt: time.Now().Add(-time.Hour),
			Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "acct", "pool_mode_retry_count": float64(0)},
			Extra:       map[string]any{"openai_passthrough": true},
		}
	}
	apiKey := func(id int64, priority int) service.Account {
		acc := oauth(id, priority)
		acc.Type = service.AccountTypeAPIKey
		acc.Credentials = map[string]any{"api_key": "sk-test", "base_url": "https://api.example.test", "pool_mode_retry_count": float64(0)}
		return acc
	}
	// 9931 OAuth 降载（熔断判定生效）；9932 选中后被槽位终检否决；9933 是实际
	// 救援账号，返回可换号的 502；9934 只有突破救援上限时才会被请求。
	accounts := []service.Account{oauth(9931, 0), oauth(9932, 1), apiKey(9933, 2), apiKey(9934, 3)}
	vetoed := accounts[1]
	vetoed.RateMultiplier = &expensive
	vetoed.UpdatedAt = time.Now()

	snapshotAccounts := make([]*service.Account, 0, len(accounts))
	for i := range accounts {
		acc := accounts[i]
		snapshotAccounts = append(snapshotAccounts, &acc)
	}
	cache := &rescueSkipSchedulerCache{fakeSchedulerCache: fakeSchedulerCache{accounts: snapshotAccounts}, latest: map[int64]*service.Account{9932: &vetoed}, armed: map[int64]bool{}}

	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Gateway.MaxAccountSwitches = 3

	accountRepo := &openAIWSFailoverHandlerAccountRepoStub{accounts: accounts}
	upstream := &rescueSkipUpstream{shedIDs: map[int64]bool{9931: true}, errorIDs: map[int64]bool{9933: true}}
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheSvc.Stop)
	concurrencySvc := service.NewConcurrencyService(&rescueSkipConcurrencyCache{scheduler: cache})
	gatewaySvc := service.NewOpenAIGatewayService(
		accountRepo, nil, nil, nil, nil, nil, nil, cfg, service.NewSchedulerSnapshotService(cache, nil, nil, nil, nil), concurrencySvc,
		service.NewBillingService(cfg, nil), nil, billingCacheSvc, upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
	)
	h := NewOpenAIGatewayHandler(
		gatewaySvc,
		concurrencySvc,
		billingCacheSvc,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, nil, nil, cfg,
	)

	group := &service.Group{
		ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive, Hydrated: true,
		RateMultiplier: 1.0, SubscriptionType: service.SubscriptionTypeStandard,
		ProfitControlEnabled: true, ProfitMinMargin: 0.5,
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"gpt-5.6-sol","input":"hello","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req.WithContext(context.WithValue(req.Context(), ctxkey.Group, group))
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
		ID: 1831, GroupID: &groupID,
		User:  &service.User{ID: 1731, Status: service.StatusActive},
		Group: group,
	})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1731, Concurrency: 0})

	h.Responses(c)

	require.NotEmpty(t, accountRepo.breakerInputs, "首个账号降载应触发熔断判定")
	calls := upstream.snapshot()
	require.NotContains(t, calls, int64(9932), "9932 被利润终检跳过，不得转发")
	require.NotContains(t, calls, int64(9934), "救援账号失败后不得再换号")
	require.Equal(t, int64(9933), calls[len(calls)-1], "救援请求落在 9933")
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.NotContains(t, rec.Body.String(), "resp_chained")
}
