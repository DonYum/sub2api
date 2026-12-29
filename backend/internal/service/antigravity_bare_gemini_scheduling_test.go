package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// 线上复现：新加的 Antigravity 账号从上游同步模型后，映射表只有 gemini-4-neon-high/-low/... 这类
// 档位变体，没有裸名 gemini-4-neon。客户端（agy 等）发的是裸名 + thinkingConfig，转发阶段能解析到
// 变体，但调度阶段 mapAntigravityModel 返回空，账号被过滤，客户端拿到
// 404 "Model \"gemini-4-neon\" is not supported by any configured account in this group"。
func syncedGemini4OnlyVariantsAccount() *Account {
	return newAntigravityAccountWithMapping(map[string]string{
		"gemini-4-neon-low":      "gemini-4-neon-low",
		"gemini-4-neon-medium":   "gemini-4-neon-medium",
		"gemini-4-neon-high":     "gemini-4-neon-high",
		"gemini-4-neon-xhigh":    "gemini-4-neon-xhigh",
		"gemini-4-hydrogen-low":  "gemini-4-hydrogen-low",
		"gemini-4-hydrogen-high": "gemini-4-hydrogen-high",
		"gemini-4-carbon":        "gemini-4-carbon",
		"gemini-3.8-flash":       "gemini-3.8-flash-tiered",
		"claude-opus-5-5-high":   "claude-opus-5-5-high",
	})
}

func TestMapAntigravityModel_BareGeminiResolvesToMappedVariant(t *testing.T) {
	account := syncedGemini4OnlyVariantsAccount()

	require.Equal(t, "gemini-4-neon-high", mapAntigravityModel(account, "gemini-4-neon"))
	require.Equal(t, "gemini-4-neon-high", mapAntigravityModel(account, "models/gemini-4-neon"))
	require.Equal(t, "gemini-4-hydrogen-high", mapAntigravityModel(account, "gemini-4-hydrogen"))
}

func TestMapAntigravityModel_BareGeminiFallbackKeepsExistingSemantics(t *testing.T) {
	account := syncedGemini4OnlyVariantsAccount()

	// 已带档位后缀的 ID 原样走常规映射。
	require.Equal(t, "gemini-4-neon-xhigh", mapAntigravityModel(account, "gemini-4-neon-xhigh"))
	// 显式配置的裸名透传和别名保持优先。
	require.Equal(t, "gemini-4-carbon", mapAntigravityModel(account, "gemini-4-carbon"))
	require.Equal(t, "gemini-3.8-flash-tiered", mapAntigravityModel(account, "gemini-3.8-flash"))
	// 映射表里没有任何变体的裸名仍然不支持。
	require.Empty(t, mapAntigravityModel(account, "gemini-4-argon"))
	// 未登记的档位后缀不会被凭空放行。
	require.Empty(t, mapAntigravityModel(account, "gemini-4-hydrogen-xhigh"))
	// 非 Gemini 模型不参与裸名解析。
	require.Empty(t, mapAntigravityModel(account, "claude-opus-5-5"))
}

func TestAntigravitySchedulingAcceptsBareGeminiWithMappedVariant(t *testing.T) {
	account := syncedGemini4OnlyVariantsAccount()
	gateway := &GatewayService{}
	compat := &GeminiMessagesCompatService{}

	for _, model := range []string{"gemini-4-neon", "gemini-4-hydrogen"} {
		require.True(t, gateway.isModelSupportedByAccount(account, model), model)
		require.True(t, gateway.isModelSupportedByAccountWithContext(context.Background(), account, model), model)
		require.True(t, compat.isModelSupportedByAccount(account, model), model)
	}

	require.False(t, gateway.isModelSupportedByAccount(account, "gemini-4-argon"))
	require.False(t, compat.isModelSupportedByAccount(account, "gemini-4-argon"))
}
