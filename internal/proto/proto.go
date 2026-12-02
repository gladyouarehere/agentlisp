// Package proto defines the JSON wire types shared by agentlisp clients.
package proto

import "encoding/json"

const (
	ProtocolVersion = 1
	MaxLineBytes    = 4 * 1024 * 1024
)

// Server error codes.
const (
	ErrInvalidJSON        = "INVALID_JSON"
	ErrUnsupportedVersion = "UNSUPPORTED_VERSION"
	ErrUnknownOp          = "UNKNOWN_OP"
	ErrInvalidParams      = "INVALID_PARAMS"
	ErrUnknownPackage     = "UNKNOWN_PACKAGE"
	ErrReadError          = "READ_ERROR"
	ErrEvalError          = "EVAL_ERROR"
	ErrCompileError       = "COMPILE_ERROR"
	ErrTimeout            = "TIMEOUT"
	ErrDispatchError      = "DISPATCH_ERROR"
	ErrUnknownAction      = "UNKNOWN_ACTION"
	ErrUnknownSystem      = "UNKNOWN_SYSTEM"
	ErrSymbolNotFound     = "SYMBOL_NOT_FOUND"
	ErrShuttingDown       = "SHUTTING_DOWN"
	ErrInternalError      = "INTERNAL_ERROR"
)

// Client-side errors are distinct from errors reported by a Lisp image.
const (
	ErrTargetNotFound     = "TARGET_NOT_FOUND"
	ErrTargetAmbiguous    = "TARGET_AMBIGUOUS"
	ErrTargetDisconnected = "TARGET_DISCONNECTED"
	ErrTransport          = "TRANSPORT"
)

const (
	ExitOK          = 0
	ExitRemoteError = 1
	ExitUsage       = 2
	ExitTarget      = 3
	ExitTimeout     = 4
	ExitTransport   = 5
)

type Request struct {
	V      int    `json:"v"`
	ID     string `json:"id,omitempty"`
	Op     string `json:"op"`
	Params any    `json:"params,omitempty"` // nil (default {}) or a JSON object
}

type Response struct {
	V          int             `json:"v"`
	ID         string          `json:"id"` // present even when the request omitted its ID
	OK         bool            `json:"ok"`
	DurationMS int64           `json:"duration_ms"`
	Result     json.RawMessage `json:"result,omitempty"` // operation-specific; may contain partial results on error
	Error      *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code          string          `json:"code"`
	ConditionType string          `json:"condition_type,omitempty"`
	Message       string          `json:"message"`
	Restarts      []string        `json:"restarts,omitzero"`
	Backtrace     []string        `json:"backtrace,omitzero"`
	Details       json.RawMessage `json:"details,omitempty"`
}

// Required lists on the wire are arrays, including when empty, never null.
type array[T any] []T

func (a array[T]) MarshalJSON() ([]byte, error) {
	if a == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]T(a))
}

// InstanceMeta is the complete <id>.json sidecar, also embedded in an info result.
type InstanceMeta struct {
	V           int           `json:"v"`
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	PID         int           `json:"pid"`
	StartedAt   string        `json:"started_at"`
	CWD         string        `json:"cwd"`
	ProjectRoot string        `json:"project_root"`
	Socket      string        `json:"socket"`
	Tags        array[string] `json:"tags"`
	Hints       string        `json:"hints"`
	Lisp        LispInfo      `json:"lisp"`
	HasDispatch bool          `json:"has_dispatch"`
}

type LispInfo struct {
	Impl    string `json:"impl"`
	Version string `json:"version"`
	Arch    string `json:"arch"`
}

type ActionInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type InfoResult struct {
	InstanceMeta
	UptimeSec     int64             `json:"uptime_sec"`
	Systems       array[string]     `json:"systems"`
	PackagesCount int               `json:"packages_count"`
	ThreadsCount  int               `json:"threads_count"`
	Capabilities  array[string]     `json:"capabilities"`
	Actions       array[ActionInfo] `json:"actions"`
	HasTestFn     bool              `json:"has_test_fn"`
	HasReloadFn   bool              `json:"has_reload_fn"`
	CaptureOutput bool              `json:"capture_output"`
	Serialize     bool              `json:"serialize"`
}

type PingResult struct {
	Pong      bool   `json:"pong"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	PID       int    `json:"pid"`
	UptimeSec int64  `json:"uptime_sec"`
}

// Optional limits and timeouts with nonzero server defaults distinguish an
// explicit 0 from omission. A nil pointer leaves the server default intact.
type EvalParams struct {
	Code           string `json:"code"`
	Package        string `json:"package,omitempty"`
	TimeoutMS      *int   `json:"timeout_ms,omitempty"`
	PrintLength    *int   `json:"print_length,omitempty"`
	PrintLevel     *int   `json:"print_level,omitempty"`
	MaxOutputBytes *int   `json:"max_output_bytes,omitempty"`
}

type EvalResult struct {
	FormsEvaluated int               `json:"forms_evaluated"`
	Package        string            `json:"package"`
	Values         array[string]     `json:"values"`
	Stdout         string            `json:"stdout"`
	Stderr         string            `json:"stderr"`
	Warnings       array[Diagnostic] `json:"warnings"`
	Truncated      bool              `json:"truncated"`
}

type Diagnostic struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	File     string `json:"file,omitempty"`
}

// LoadFileParams and LoadFileResult also serve compile_file (without Force).
type LoadFileParams struct {
	Path         string `json:"path"`
	Force        bool   `json:"force,omitempty"`
	IncludeNotes bool   `json:"include_notes,omitempty"`
	TimeoutMS    *int   `json:"timeout_ms,omitempty"`
}

type LoadFileResult struct {
	Path        string            `json:"path"`
	Compiled    bool              `json:"compiled"`
	Loaded      bool              `json:"loaded"`
	WarningsP   bool              `json:"warnings_p"`
	FailureP    bool              `json:"failure_p"`
	Stdout      string            `json:"stdout"`
	Stderr      string            `json:"stderr"`
	Diagnostics array[Diagnostic] `json:"diagnostics"`
	Truncated   bool              `json:"truncated"`
}

type ReloadParams struct {
	System    string `json:"system,omitempty"`
	Force     bool   `json:"force,omitempty"`
	TimeoutMS *int   `json:"timeout_ms,omitempty"`
}

type ReloadResult struct {
	System      string            `json:"system"`
	Stdout      string            `json:"stdout"`
	Stderr      string            `json:"stderr"`
	Diagnostics array[Diagnostic] `json:"diagnostics"`
	Truncated   bool              `json:"truncated"`
}

type TestParams struct {
	System    string `json:"system,omitempty"`
	TimeoutMS *int   `json:"timeout_ms,omitempty"`
}

type TestResult struct {
	System      string            `json:"system"`
	Passed      bool              `json:"passed"`
	Values      array[string]     `json:"values"`
	Stdout      string            `json:"stdout"`
	Stderr      string            `json:"stderr"`
	Diagnostics array[Diagnostic] `json:"diagnostics"`
	Truncated   bool              `json:"truncated"`
}

// An introspect result varies by Kind; Response.Result preserves its shape.
type IntrospectParams struct {
	Kind    string `json:"kind"`
	Symbol  string `json:"symbol,omitempty"`
	Package string `json:"package,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	Code    string `json:"code,omitempty"`
	Limit   *int   `json:"limit,omitempty"`
}

type LogEntry struct {
	Seq     int64  `json:"seq"`
	TS      string `json:"ts"`
	Level   string `json:"level"`
	Stream  string `json:"stream"`
	Message string `json:"message"`
}

type LogsParams struct {
	Tail     *int  `json:"tail,omitempty"`
	SinceSeq int64 `json:"since_seq,omitempty"`
}

type LogsResult struct {
	Entries   array[LogEntry] `json:"entries"`
	LatestSeq int64           `json:"latest_seq"`
	Dropped   int64           `json:"dropped"`
}

type ActionParams struct {
	Name      string         `json:"name"`
	Args      map[string]any `json:"args,omitzero"`
	TimeoutMS *int           `json:"timeout_ms,omitempty"`
}

type ActionResult struct {
	Name      string        `json:"name"`
	Values    array[string] `json:"values"`
	Stdout    string        `json:"stdout"`
	Stderr    string        `json:"stderr"`
	Truncated bool          `json:"truncated"`
}

// UpdateMetaParams is a patch: nil leaves a field unchanged; an empty string
// or non-nil empty slice deliberately clears the corresponding field.
type UpdateMetaParams struct {
	Description *string  `json:"description,omitempty"`
	Hints       *string  `json:"hints,omitempty"`
	Tags        []string `json:"tags,omitzero"`
	ProjectRoot *string  `json:"project_root,omitempty"`
}

type ShutdownParams struct {
	ExitProcess bool `json:"exit_process"`
}

type ShutdownResult struct {
	Stopping    bool `json:"stopping"`
	ExitProcess bool `json:"exit_process"`
}
