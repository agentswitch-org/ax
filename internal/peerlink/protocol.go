package peerlink

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

const (
	ProtoVersion      = 1
	MaxFrameBytes     = 8 << 20
	TransferChunkCap  = 256 << 10
	MediaChunkSize    = 64 << 10 // yield the shared writer between thumbnail/video chunks
	MaxPTYStreams     = 32
	MaxPTYChunkBytes  = 64 << 10
	MaxPTYQueueBytes  = 2 << 20
	MaxConcurrentRPCs = 32
)

const (
	FrameHello        = "hello"
	FrameWelcome      = "welcome"
	FrameReport       = "report"
	FrameTurnsChanged = "turns_changed"
	FrameRPCReq       = "rpc_req"
	FrameRPCRes       = "rpc_res"
	FrameRPCCancel    = "rpc_cancel"
	FramePTYOpen      = "pty_open"
	FramePTYReady     = "pty_ready"
	FramePTYData      = "pty_data"
	FramePTYResize    = "pty_resize"
	FramePTYClose     = "pty_close"
)

const (
	MethodReport         = "report"
	MethodTurns          = "turns"
	MethodSend           = "send"
	MethodLaunch         = "launch"
	MethodTernLocation   = "tern_location"
	MethodResume         = "resume"
	MethodKill           = "kill"
	MethodSetMeta        = "set_meta"
	MethodSetPermissions = "set_permissions"
	MethodSearch         = "search"
	MethodCheck          = "check"
	MethodDirs           = "dirs"
	MethodForkLocal      = "fork_local"
	MethodExportIR       = "export_ir"
	MethodExportIRBegin  = "export_ir_begin"
	MethodExportIRChunk  = "export_ir_chunk"
	MethodExportIRClose  = "export_ir_close"
	MethodImportIR       = "import_ir"
	MethodImportIRBegin  = "import_ir_begin"
	MethodImportIRChunk  = "import_ir_chunk"
	MethodImportIRCommit = "import_ir_commit"
	MethodImportIRAbort  = "import_ir_abort"
	MethodUploadBegin    = "upload_begin"
	MethodUploadChunk    = "upload_chunk"
	MethodUploadCommit   = "upload_commit"
	MethodUploadAbort    = "upload_abort"
	MethodMediaOpen      = "media_open"
	MethodMediaRead      = "media_read"
	MethodMediaClose     = "media_close"
)

const (
	ErrCodeNotFound         = "not_found"
	ErrCodeInvalidInput     = "invalid_input"
	ErrCodeAmbiguous        = "ambiguous"
	ErrCodeNoMux            = "no_mux"
	ErrCodeInternal         = "internal"
	ErrCodeThreadUnverified = "thread_unverified"
	ErrCodeTextStaged       = "text_staged"
	ErrCodeSessionInUse     = "session_in_use"
	ErrCodeDeliveryUnknown  = "delivery_unknown"
)

type Frame struct {
	Type      string          `json:"type"`
	ID        uint64          `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	StreamID  uint64          `json:"stream_id,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
	Data      []byte          `json:"data,omitempty"`
	Cols      uint16          `json:"cols,omitempty"`
	Rows      uint16          `json:"rows,omitempty"`
	ExitCode  int             `json:"exit_code,omitempty"`
}

type HelloMsg struct {
	Proto      int             `json:"proto"`
	Name       string          `json:"name"`
	NodeID     string          `json:"node_id"`
	Hostname   string          `json:"hostname,omitempty"`
	Capability wire.Capability `json:"capability,omitempty"`
}

type WelcomeMsg struct {
	Proto         int    `json:"proto"`
	Name          string `json:"name"`
	ServerNodeID  string `json:"server_node_id,omitempty"`
	ServerVersion string `json:"server_version,omitempty"`
}

type ReportMsg struct {
	Report wire.Report `json:"report"`
}

type TurnsReq struct {
	SessionID    string `json:"session_id"`
	Limit        int    `json:"limit"`
	IncludeTools bool   `json:"include_tools"`
	TraceSummary bool   `json:"trace_summary,omitempty"`
	HistoryOnly  bool   `json:"history_only,omitempty"`
	Watch        bool   `json:"watch,omitempty"`
	KnownTurns   []byte `json:"known_turns,omitempty"`
}

type TurnsRes struct {
	Turns      []session.Turn     `json:"turns"`
	ReuseFrom  int                `json:"reuse_from,omitempty"`
	ReuseCount int                `json:"reuse_count,omitempty"`
	LiveStatus session.LiveStatus `json:"live_status"`
	ResolvedID string             `json:"resolved_id,omitempty"`
}

type SendReq struct {
	ResumeIfStopped bool   `json:"resume_if_stopped,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	SessionID       string `json:"session_id"`
	Text            string `json:"text,omitempty"`
	Enter           bool   `json:"enter"`
	Interrupt       bool   `json:"interrupt,omitempty"`
}

type TargetLocation struct {
	Instance    string `json:"instance,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	Session     string `json:"session,omitempty"`
	WindowID    string `json:"window_id,omitempty"`
	Window      string `json:"window,omitempty"`
	DisplayPath string `json:"display_path,omitempty"`
}

type TernLocationReq struct {
	Location TargetLocation `json:"location"`
	Verb     string         `json:"verb"`
	Value    string         `json:"value,omitempty"`
}

type TernLocationRes struct {
	Location TargetLocation `json:"location"`
	PaneID   string         `json:"pane_id,omitempty"`
}

type LaunchReq struct {
	Harness  string          `json:"harness"`
	Dir      string          `json:"dir"`
	Model    string          `json:"model,omitempty"`
	Yolo     bool            `json:"yolo,omitempty"`
	Args     []string        `json:"args,omitempty"`
	Target   string          `json:"target,omitempty"`
	Location *TargetLocation `json:"location,omitempty"`
	Focus    bool            `json:"focus,omitempty"`
}

type LaunchRes struct {
	ID       string          `json:"id"`
	Harness  string          `json:"harness"`
	Format   string          `json:"format,omitempty"`
	Dir      string          `json:"dir"`
	PaneID   string          `json:"pane_id,omitempty"`
	Location *TargetLocation `json:"location,omitempty"`
}

type ResumeReq struct {
	SessionID     string          `json:"session_id"`
	Model         string          `json:"model,omitempty"`
	Yolo          bool            `json:"yolo,omitempty"`
	Args          string          `json:"args,omitempty"`
	Target        string          `json:"target,omitempty"`
	Location      *TargetLocation `json:"location,omitempty"`
	NoFocus       bool            `json:"no_focus,omitempty"`
	RestoreTarget bool            `json:"restore_target,omitempty"`
}

type KillReq struct {
	SessionID string `json:"session_id"`
}

type SetMetaReq struct {
	SessionID    string   `json:"session_id"`
	Name         *string  `json:"name,omitempty"`
	Group        *string  `json:"group,omitempty"`
	AddLabels    []string `json:"add_labels,omitempty"`
	RemoveLabels []string `json:"remove_labels,omitempty"`
	Archived     *bool    `json:"archived,omitempty"`
}

type SetPermissionsReq struct {
	SessionID string `json:"session_id"`
	Mode      string `json:"mode"`
}

type SearchReq struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

type SearchHit struct {
	ID      string `json:"id"`
	Harness string `json:"harness"`
	Title   string `json:"title"`
	Name    string `json:"name,omitempty"`
	Dir     string `json:"dir,omitempty"`
	Matches int    `json:"matches"`
	Lines   []int  `json:"lines,omitempty"`
}

type SearchRes struct {
	Hits []SearchHit `json:"hits"`
}

type CheckRes struct {
	NodeID                string              `json:"node_id,omitempty"`
	OS                    string              `json:"os,omitempty"`
	Shell                 string              `json:"shell,omitempty"`
	Home                  string              `json:"home,omitempty"`
	Harnesses             []string            `json:"harnesses,omitempty"`
	RecentDirs            []string            `json:"recent_dirs,omitempty"`
	RecentDirsByHarness   map[string][]string `json:"recent_dirs_by_harness,omitempty"`
	RecentModelsByHarness map[string][]string `json:"recent_models_by_harness,omitempty"`
}

type DirsReq struct {
	Prefix string `json:"prefix,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type DirsRes struct {
	Home       string   `json:"home,omitempty"`
	Prefix     string   `json:"prefix,omitempty"`
	Exists     bool     `json:"exists"`
	Dirs       []string `json:"dirs"`
	RecentDirs []string `json:"recent_dirs,omitempty"`
}

// ForkLocalReq never carries transcript data. Both Sessions belong to
// this connector, which performs the same export and import locally.
type ForkLocalReq struct {
	SessionID   string           `json:"session_id"`
	Destination ImportIRBeginReq `json:"destination"`
}

type ExportIRReq struct {
	SessionID string `json:"session_id"`
}

type ExportIRRes struct {
	Conversation convert.Conversation `json:"conversation"`
}

type ExportIRBeginRes struct {
	HandleID string `json:"handle_id,omitempty"`
	Size     int64  `json:"size"`
	Data     []byte `json:"data,omitempty"`
	EOF      bool   `json:"eof"`
}

type ExportIRChunkReq struct {
	HandleID string `json:"handle_id"`
	Limit    int    `json:"limit,omitempty"`
}

type ExportIRChunkRes struct {
	Data []byte `json:"data,omitempty"`
	EOF  bool   `json:"eof"`
}

type ExportIRCloseReq struct {
	HandleID string `json:"handle_id"`
}

type ImportIRBeginReq struct {
	Harness  string          `json:"harness"`
	Dir      string          `json:"dir"`
	Model    string          `json:"model,omitempty"`
	Name     string          `json:"name,omitempty"`
	Yolo     bool            `json:"yolo,omitempty"`
	Args     string          `json:"args,omitempty"`
	Target   string          `json:"target,omitempty"`
	Location *TargetLocation `json:"location,omitempty"`
	Launch   bool            `json:"launch"`
	Focus    bool            `json:"focus,omitempty"`
	Size     int64           `json:"size"`
}

type ImportIRBeginRes struct {
	TransferID string `json:"transfer_id"`
}

type ImportIRChunkReq struct {
	TransferID string `json:"transfer_id"`
	Data       []byte `json:"data"`
}

type ImportIRCommitReq struct {
	TransferID string `json:"transfer_id"`
}

type ImportIRAbortReq struct {
	TransferID string `json:"transfer_id"`
}

type UploadAbortReq struct {
	UploadID string `json:"upload_id"`
}

type ImportIRReq struct {
	Conversation convert.Conversation `json:"conversation"`
	Harness      string               `json:"harness"`
	Dir          string               `json:"dir"`
	Model        string               `json:"model,omitempty"`
	Name         string               `json:"name,omitempty"`
	Yolo         bool                 `json:"yolo,omitempty"`
	Args         string               `json:"args,omitempty"`
	Target       string               `json:"target,omitempty"`
	Location     *TargetLocation      `json:"location,omitempty"`
	Launch       bool                 `json:"launch"`
	Focus        bool                 `json:"focus,omitempty"`
}

func (r ImportIRReq) Begin(size int64) ImportIRBeginReq {
	return ImportIRBeginReq{
		Harness: r.Harness, Dir: r.Dir, Model: r.Model, Name: r.Name,
		Yolo: r.Yolo, Args: r.Args, Target: r.Target, Location: r.Location,
		Launch: r.Launch, Focus: r.Focus, Size: size,
	}
}

func (r ImportIRBeginReq) WithConversation(conv convert.Conversation) ImportIRReq {
	return ImportIRReq{
		Harness: r.Harness, Dir: r.Dir, Model: r.Model, Name: r.Name,
		Yolo: r.Yolo, Args: r.Args, Target: r.Target, Location: r.Location,
		Launch: r.Launch, Focus: r.Focus, Conversation: conv,
	}
}

type ImportIRRes struct {
	ID          string          `json:"id"`
	Harness     string          `json:"harness"`
	Dir         string          `json:"dir"`
	Model       string          `json:"model,omitempty"`
	Name        string          `json:"name,omitempty"`
	Messages    int             `json:"messages"`
	Launched    bool            `json:"launched"`
	LaunchError string          `json:"launch_error,omitempty"`
	PaneID      string          `json:"pane_id,omitempty"`
	Location    *TargetLocation `json:"location,omitempty"`
	Losses      map[string]int  `json:"losses,omitempty"`
	Notes       map[string]int  `json:"notes,omitempty"`
}

type UploadBeginReq struct {
	SessionID string `json:"session_id,omitempty"`
	Name      string `json:"name"`
	MIME      string `json:"mime,omitempty"`
	Size      int64  `json:"size"`
}

type UploadBeginRes struct {
	UploadID string `json:"upload_id"`
}

type UploadChunkReq struct {
	UploadID string `json:"upload_id"`
	Data     []byte `json:"data"`
}

type UploadCommitReq struct {
	UploadID string `json:"upload_id"`
}

type AttachmentResult struct {
	Path string `json:"path"`
	Name string `json:"name"`
	MIME string `json:"mime"`
	Size int64  `json:"size"`
	Kind string `json:"kind"`
}

type MediaOpenReq struct {
	SessionID  string `json:"session_id"`
	Path       string `json:"path"`
	MetaOnly   bool   `json:"meta_only,omitempty"`
	Thumbnail  bool   `json:"thumbnail,omitempty"`
	HasRange   bool   `json:"has_range,omitempty"`
	RangeStart int64  `json:"range_start,omitempty"`
	RangeEnd   int64  `json:"range_end,omitempty"`
}

type MediaOpenRes struct {
	HandleID    string    `json:"handle_id,omitempty"`
	Name        string    `json:"name"`
	ContentType string    `json:"content_type"`
	Kind        string    `json:"kind"`
	ModTime     time.Time `json:"mod_time,omitzero"`
	Size        int64     `json:"size"`
	Data        []byte    `json:"data,omitempty"`
	EOF         bool      `json:"eof"`
}

type MediaReadReq struct {
	HandleID string `json:"handle_id"`
	Limit    int    `json:"limit,omitempty"`
}

type MediaReadRes struct {
	Data []byte `json:"data,omitempty"`
	EOF  bool   `json:"eof"`
}

type MediaCloseReq struct {
	HandleID string `json:"handle_id"`
}

type PTYOpenReq struct {
	SessionID  string `json:"session_id"`
	Cols       uint16 `json:"cols"`
	Rows       uint16 `json:"rows"`
	Yolo       bool   `json:"yolo,omitempty"`
	Args       string `json:"args,omitempty"`
	HideStatus bool   `json:"hide_status,omitempty"`
	AttachOnly bool   `json:"attach_only,omitempty"`
}

type RPCError struct {
	Code    string
	Message string
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func ValidPeerName(name string) bool {
	s := strings.TrimSpace(name)
	if s == "" || len(s) > 64 || strings.EqualFold(s, "local") || strings.HasPrefix(s, "-") {
		return false
	}
	return !strings.ContainsAny(s, "/\\\x00\r\n\t ")
}
