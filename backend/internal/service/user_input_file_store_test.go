//go:build unit

package service

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/stretchr/testify/require"
)

func TestFileUsageUserInputStoreWritesDailyJSONL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "inputs")
	store, err := NewFileUsageUserInputStore(dir)
	require.NoError(t, err)

	loc := timezone.Location()
	day1 := time.Date(2026, 12, 9, 23, 59, 0, 0, loc)
	day2 := day1.Add(2 * time.Minute)
	ctx := context.Background()
	require.NoError(t, store.SaveUsageUserInput(ctx, UsageUserInputRecord{RequestID: "r1", APIKeyID: 7, UserID: 3, Model: "m", UserInput: " 第一条\n多行 ", CreatedAt: day1}))
	require.NoError(t, store.SaveUsageUserInput(ctx, UsageUserInputRecord{RequestID: "r2", APIKeyID: 7, UserID: 3, Model: "m", UserInput: "second", CreatedAt: day1}))
	require.NoError(t, store.SaveUsageUserInput(ctx, UsageUserInputRecord{RequestID: "r3", APIKeyID: 7, UserID: 3, Model: "m", UserInput: "next day", CreatedAt: day2}))
	// 空输入、缺 request_id 或 api_key 的记录不落盘。
	require.NoError(t, store.SaveUsageUserInput(ctx, UsageUserInputRecord{RequestID: "r4", APIKeyID: 7, UserInput: "  ", CreatedAt: day1}))
	require.NoError(t, store.SaveUsageUserInput(ctx, UsageUserInputRecord{RequestID: "", APIKeyID: 7, UserInput: "x", CreatedAt: day1}))

	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	readLines := func(name string) []usageUserInputFileLine {
		path := filepath.Join(dir, name)
		fi, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
		f, err := os.Open(path)
		require.NoError(t, err)
		defer f.Close()
		var out []usageUserInputFileLine
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var l usageUserInputFileLine
			require.NoError(t, json.Unmarshal(sc.Bytes(), &l))
			out = append(out, l)
		}
		require.NoError(t, sc.Err())
		return out
	}
	first := readLines("usage_user_inputs-2026-12-09.jsonl")
	require.Len(t, first, 2)
	require.Equal(t, "r1", first[0].RequestID)
	require.Equal(t, "第一条\n多行", first[0].UserInput)
	require.Equal(t, int64(7), first[0].APIKeyID)
	require.Equal(t, int64(3), first[0].UserID)
	require.Equal(t, "r2", first[1].RequestID)
	second := readLines("usage_user_inputs-2026-12-10.jsonl")
	require.Len(t, second, 1)
	require.Equal(t, "next day", second[0].UserInput)

	// 清理：早于截止日的整天文件删除，截止日当天与无关文件保留。
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("keep"), 0o600))
	removed, err := store.CleanupExpiredUsageUserInputs(ctx, day2)
	require.NoError(t, err)
	require.Equal(t, int64(1), removed)
	_, err = os.Stat(filepath.Join(dir, "usage_user_inputs-2026-12-09.jsonl"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(dir, "usage_user_inputs-2026-12-10.jsonl"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, "notes.txt"))
	require.NoError(t, err)
}
