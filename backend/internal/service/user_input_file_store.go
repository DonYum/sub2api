package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
)

const (
	usageUserInputFilePrefix = "usage_user_inputs-"
	usageUserInputFileSuffix = ".jsonl"
	usageUserInputDateLayout = "2006-01-02"
	contentRefusalFilePrefix = "kiro_content_refusals-"
)

// FileUsageUserInputStore 把用户输入按天追加写入 JSONL 文件（每行一条记录），
// 文件名 usage_user_inputs-YYYY-MM-DD.jsonl，日期按服务配置的时区切分。
// 用于把落盘数据放到独立数据盘，不占数据库所在磁盘。
type FileUsageUserInputStore struct {
	dir string
	mu  sync.Mutex
}

type usageUserInputFileLine struct {
	CreatedAt string `json:"created_at"`
	RequestID string `json:"request_id"`
	APIKeyID  int64  `json:"api_key_id"`
	UserID    int64  `json:"user_id"`
	Model     string `json:"model"`
	UserInput string `json:"user_input"`
}

// NewFileUsageUserInputStore 创建目录（权限 0700）并返回文件存储。
func NewFileUsageUserInputStore(dir string) (*FileUsageUserInputStore, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, fmt.Errorf("usage user input dir is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create usage user input dir: %w", err)
	}
	return &FileUsageUserInputStore{dir: dir}, nil
}

func (s *FileUsageUserInputStore) SaveUsageUserInput(_ context.Context, record UsageUserInputRecord) error {
	requestID := strings.TrimSpace(record.RequestID)
	userInput := strings.TrimSpace(record.UserInput)
	if s == nil || requestID == "" || record.APIKeyID <= 0 || userInput == "" {
		return nil
	}
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	createdAt = createdAt.In(timezone.Location())
	line, err := json.Marshal(usageUserInputFileLine{
		CreatedAt: createdAt.Format(time.RFC3339Nano),
		RequestID: requestID,
		APIKeyID:  record.APIKeyID,
		UserID:    record.UserID,
		Model:     strings.TrimSpace(record.Model),
		UserInput: userInput,
	})
	if err != nil {
		return err
	}
	return s.appendLine(usageUserInputFilePrefix+createdAt.Format(usageUserInputDateLayout)+usageUserInputFileSuffix, append(line, '\n'))
}

type contentRefusalFileLine struct {
	CreatedAt   string               `json:"created_at"`
	RequestID   string               `json:"request_id"`
	APIKeyID    int64                `json:"api_key_id"`
	UserID      int64                `json:"user_id"`
	AccountID   int64                `json:"account_id"`
	AccountName string               `json:"account_name"`
	Model       string               `json:"model"`
	Category    string               `json:"category"`
	Session     string               `json:"session,omitempty"`
	Internal    bool                 `json:"internal,omitempty"`
	Turns       []ContentRefusalTurn `json:"turns,omitempty"`
}

// SaveContentRefusal 把一次 Kiro 内容拒答追加写入 kiro_content_refusals-YYYY-MM-DD.jsonl，
// 与用户输入记录同目录、同时区切日、同保留期。
func (s *FileUsageUserInputStore) SaveContentRefusal(record ContentRefusalRecord) error {
	if s == nil || strings.TrimSpace(record.Category) == "" {
		return nil
	}
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	createdAt = createdAt.In(timezone.Location())
	line, err := json.Marshal(contentRefusalFileLine{
		CreatedAt:   createdAt.Format(time.RFC3339Nano),
		RequestID:   strings.TrimSpace(record.RequestID),
		APIKeyID:    record.APIKeyID,
		UserID:      record.UserID,
		AccountID:   record.AccountID,
		AccountName: record.AccountName,
		Model:       strings.TrimSpace(record.Model),
		Category:    strings.TrimSpace(record.Category),
		Session:     record.Session,
		Internal:    record.Internal,
		Turns:       record.Turns,
	})
	if err != nil {
		return err
	}
	return s.appendLine(contentRefusalFilePrefix+createdAt.Format(usageUserInputDateLayout)+usageUserInputFileSuffix, append(line, '\n'))
}

func (s *FileUsageUserInputStore) appendLine(name string, line []byte) error {
	path := filepath.Join(s.dir, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// BatchGetUsageUserInputs 文件存储不提供按请求回查（管理端已不展示用户输入）。
func (s *FileUsageUserInputStore) BatchGetUsageUserInputs(context.Context, []UsageUserInputKey) (map[UsageUserInputKey]string, error) {
	return map[UsageUserInputKey]string{}, nil
}

// CleanupExpiredUsageUserInputs 删除日期早于 before 所在日的整天文件，返回删除的文件数。
func (s *FileUsageUserInputStore) CleanupExpiredUsageUserInputs(_ context.Context, before time.Time) (int64, error) {
	if s == nil {
		return 0, nil
	}
	cutoff := before.In(timezone.Location()).Format(usageUserInputDateLayout)
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, err
	}
	var removed int64
	for _, e := range entries {
		name := e.Name()
		prefix := ""
		for _, p := range []string{usageUserInputFilePrefix, contentRefusalFilePrefix} {
			if strings.HasPrefix(name, p) {
				prefix = p
			}
		}
		if e.IsDir() || prefix == "" || !strings.HasSuffix(name, usageUserInputFileSuffix) {
			continue
		}
		day := strings.TrimSuffix(strings.TrimPrefix(name, prefix), usageUserInputFileSuffix)
		if _, err := time.Parse(usageUserInputDateLayout, day); err != nil || day >= cutoff {
			continue
		}
		s.mu.Lock()
		err := os.Remove(filepath.Join(s.dir, name))
		s.mu.Unlock()
		if err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}
