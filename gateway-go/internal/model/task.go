package model

import "time"

// TaskStatus 表示审查任务状态机的状态。
type TaskStatus string

const (
	TaskPending         TaskStatus = "PENDING"
	TaskRunning         TaskStatus = "RUNNING"
	TaskCompleted       TaskStatus = "COMPLETED"
	TaskFailed          TaskStatus = "FAILED"
	TaskSuperseded      TaskStatus = "SUPERSEDED"
	TaskPendingApproval TaskStatus = "PENDING_APPROVAL"
)

// IsTerminal 判断任务是否已进入终态。
func (s TaskStatus) IsTerminal() bool {
	switch s {
	case TaskCompleted, TaskFailed, TaskSuperseded:
		return true
	default:
		return false
	}
}

// ReviewTask 对应 review_tasks 表，记录一次 PR 审查任务的全生命周期。
type ReviewTask struct {
	ID     uint64 `gorm:"primaryKey"`
	TaskNo string `gorm:"size:64;not null;uniqueIndex"` // 对外暴露的任务编号

	RepoFullName string `gorm:"size:255;not null;index:idx_repo_pr,priority:1"`
	PRNumber     int    `gorm:"not null;index:idx_repo_pr,priority:2"`
	HeadSHA      string `gorm:"size:64;not null;index"`
	BaseSHA      string `gorm:"size:64"`
	EventType    string `gorm:"size:32"` // opened / synchronize / reopened / manual

	// DeliveryID 为 GitHub Webhook 的 X-GitHub-Delivery，用于幂等去重；手动任务为 NULL。
	DeliveryID *string `gorm:"size:128;uniqueIndex"`

	Status     TaskStatus `gorm:"size:32;not null;index"`
	Model      string     `gorm:"size:128"`
	RetryCount int        `gorm:"not null;default:0"` // Worker 崩溃/失联后的自动重试次数

	DiffPath      string `gorm:"size:512"`
	WorkspacePath string `gorm:"size:512"`

	// 统计信息
	DurationMS   int64   `gorm:"not null;default:0"`
	InputTokens  int64   `gorm:"not null;default:0"`
	OutputTokens int64   `gorm:"not null;default:0"`
	CostCNY      float64 `gorm:"type:numeric(12,6);not null;default:0"`

	Summary string `gorm:"type:text"`
	LGTM    bool   `gorm:"not null;default:false"`

	ErrorMessage string `gorm:"type:text"`

	StartedAt  *time.Time
	FinishedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time

	Findings []ReviewFinding `gorm:"foreignKey:TaskID;constraint:OnDelete:CASCADE"`
}

// ReviewFinding 对应 review_findings 表，记录结构化缺陷与行号位置。
type ReviewFinding struct {
	ID     uint64 `gorm:"primaryKey"`
	TaskID uint64 `gorm:"not null;index"`

	FilePath string  `gorm:"size:512;not null"`
	Line     int     `gorm:"not null"`          // 右侧（新文件）行号
	Side     string  `gorm:"size:16;default:RIGHT"`
	Severity string  `gorm:"size:32;not null"` // INFO / LOW / MEDIUM / HIGH / CRITICAL
	Category string  `gorm:"size:64"`          // bug / concurrency / security / performance
	Title    string  `gorm:"size:255;not null"`
	Message  string  `gorm:"type:text;not null"`
	// Suggestion 为可一键采纳的 Suggested Change 代码
	Suggestion string  `gorm:"type:text"`
	Confidence float64 `gorm:"type:numeric(4,3);not null;default:0"`

	// PostedInline 表示是否成功作为行级 Inline Comment 回写；否则降级进 Summary
	PostedInline bool `gorm:"not null;default:false"`

	CreatedAt time.Time
}
