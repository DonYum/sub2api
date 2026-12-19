package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Kiro 内容拒答（stop_reason=refusal 且带 category，如 REASONING_EXTRACTION/BIO/CYBER）
// 会原样返回给客户端、不换号（见 anthropic_empty_or_refusal.go）。这里把每次内容拒答
// 记下来，用于分析哪些请求会触发拒答：
//   - 日志一行（不含内容）：账号、类别、key、request_id、会话；
//   - 用户输入记录目录（usage_user_input.dir 配置为文件存储时）按天追加一条 JSONL，
//     带请求最后几轮消息的文字。和鸣/Raft 流量按用户输入记录的规则不记内容。
const (
	anthropicContentRefusalContextKey = "anthropic_content_refusal_category"
	contentRefusalMaxTurns            = 3
	contentRefusalMaxTurnRunes        = 2000
	contentRefusalMaxSessionRunes     = 200
)

// ContentRefusalTurn 是被拒请求里的一轮消息（已脱敏、已截断）。
type ContentRefusalTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// ContentRefusalRecord 是一次内容拒答的记录。
type ContentRefusalRecord struct {
	CreatedAt   time.Time
	RequestID   string
	APIKeyID    int64
	UserID      int64
	AccountID   int64
	AccountName string
	Model       string
	Category    string
	Session     string
	Internal    bool
	Turns       []ContentRefusalTurn
}

// contentRefusalCategory 返回内容拒答的类别；不是内容拒答时返回空串。
func (d *anthropicMessagesFailoverDetector) contentRefusalCategory() string {
	if d == nil || d.stopReason != "refusal" {
		return ""
	}
	return d.refusalCategory
}

// markAnthropicContentRefusal 在响应处理时把内容拒答类别放进请求上下文，
// 由持有请求体的转发层取出并记录。
func markAnthropicContentRefusal(c *gin.Context, d *anthropicMessagesFailoverDetector) {
	if c == nil {
		return
	}
	if category := d.contentRefusalCategory(); category != "" {
		c.Set(anthropicContentRefusalContextKey, category)
	}
}

// takeAnthropicContentRefusal 取出并清除本次上游尝试的拒答类别，换号重试时不会重复记录。
func takeAnthropicContentRefusal(c *gin.Context) string {
	if c == nil {
		return ""
	}
	v, ok := c.Get(anthropicContentRefusalContextKey)
	if !ok {
		return ""
	}
	c.Set(anthropicContentRefusalContextKey, "")
	category, _ := v.(string)
	return strings.TrimSpace(category)
}

// recordAnthropicContentRefusalIfAny 在一次上游尝试结束后调用：有内容拒答就写日志和记录。
func recordAnthropicContentRefusalIfAny(ctx context.Context, c *gin.Context, account *Account, model string, body []byte) {
	category := takeAnthropicContentRefusal(c)
	if category == "" {
		return
	}
	rec := ContentRefusalRecord{
		CreatedAt: time.Now().UTC(),
		RequestID: resolveUsageBillingRequestID(ctx, ""),
		Model:     strings.TrimSpace(model),
		Category:  category,
		Session:   trimRunes(strings.TrimSpace(gjson.GetBytes(body, "metadata.user_id").String()), contentRefusalMaxSessionRunes),
		Internal:  isInternalPlatformTraffic(body),
	}
	if apiKey := getAPIKeyFromContext(c); apiKey != nil {
		rec.APIKeyID = apiKey.ID
		rec.UserID = apiKey.UserID
	}
	if account != nil {
		rec.AccountID = account.ID
		rec.AccountName = account.Name
	}
	logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] content refusal: account=%d category=%s api_key=%d model=%s request_id=%s internal=%v",
		rec.AccountID, rec.Category, rec.APIKeyID, rec.Model, rec.RequestID, rec.Internal)

	store, ok := getUsageUserInputStore().(*FileUsageUserInputStore)
	if !ok || store == nil {
		return
	}
	if !rec.Internal {
		rec.Turns = extractContentRefusalTurns(body, contentRefusalMaxTurns, contentRefusalMaxTurnRunes)
	}
	if err := store.SaveContentRefusal(rec); err != nil {
		logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] save content refusal failed: request_id=%s err=%v", rec.RequestID, err)
	}
}

// extractContentRefusalTurns 取 Anthropic Messages 请求最后 maxTurns 条消息的文字：
// text 原文，tool_use 记工具名和参数，tool_result 记返回内容，thinking 只记长度，图片只记占位。
// 每条脱敏后截断到 maxRunes。
func extractContentRefusalTurns(body []byte, maxTurns, maxRunes int) []ContentRefusalTurn {
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() || maxTurns <= 0 {
		return nil
	}
	all := messages.Array()
	start := len(all) - maxTurns
	if start < 0 {
		start = 0
	}
	turns := make([]ContentRefusalTurn, 0, len(all)-start)
	for _, msg := range all[start:] {
		text := strings.TrimSpace(contentRefusalMessageText(msg.Get("content")))
		turns = append(turns, ContentRefusalTurn{
			Role: strings.TrimSpace(msg.Get("role").String()),
			Text: trimRunes(redactContentModerationSecrets(text), maxRunes),
		})
	}
	return turns
}

func contentRefusalMessageText(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.String()
	}
	if !content.IsArray() {
		return ""
	}
	var parts []string
	for _, block := range content.Array() {
		switch block.Get("type").String() {
		case "text":
			parts = append(parts, block.Get("text").String())
		case "tool_use", "server_tool_use":
			parts = append(parts, fmt.Sprintf("[tool_use %s] %s", block.Get("name").String(), block.Get("input").Raw))
		case "tool_result", "web_search_tool_result":
			parts = append(parts, "[tool_result] "+contentRefusalMessageText(block.Get("content")))
		case "thinking":
			parts = append(parts, fmt.Sprintf("[thinking %d chars]", len([]rune(block.Get("thinking").String()))))
		case "redacted_thinking":
			parts = append(parts, "[redacted_thinking]")
		case "image", "document":
			parts = append(parts, "["+block.Get("type").String()+"]")
		}
	}
	return strings.Join(parts, "\n")
}
