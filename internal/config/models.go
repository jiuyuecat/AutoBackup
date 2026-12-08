package config

// 任务类型。
const (
	TaskTypeFull        = "full"
	TaskTypeIncremental = "incremental"
)

// 过滤器类型。
const (
	FilterKindInclude = "include"
	FilterKindExclude = "exclude"
)

// Task 对应 tasks 表。时间字段为 RFC3339 UTC 字符串，原样存取。
type Task struct {
	ID               string
	Name             string
	Type             string // "full" | "incremental"
	Enabled          bool
	SourcePath       string
	TargetPath       string
	Depth            int
	Schedule         string
	ScheduleDays     string
	CompressionLevel int
	AutoDelete       bool
	KeepCount        int
	KeepVersions     int
	KeepTime         string
	Blocksize        int64
	DblockSize       int64
	CreatedAt        string
	UpdatedAt        string
	Filters          []Filter
}

// Filter 对应 task_filters 表。
type Filter struct {
	ID      int64
	TaskID  string
	Kind    string // "include" | "exclude"
	Pattern string
	Ord     int
}

// TaskState 对应 task_state 表。空字符串表示该列未设置。
type TaskState struct {
	TaskID        string
	NextRun       string
	LastRun       string
	LastStatus    string
	LastElapsedMS int64
	LastError     string
}

// RunHistory 对应 run_history 表。空字符串表示该列未设置。
type RunHistory struct {
	ID         string
	TaskID     string
	Kind       string
	StartedAt  string
	FinishedAt string
	Status     string
	FilesTotal int64
	FilesDone  int64
	BytesTotal int64
	BytesDone  int64
	Output     string
	Error      string
}
