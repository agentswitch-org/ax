package adapter

import (
	"encoding/json"
	"time"
)

// ProtocolVersion is the current JSON-RPC 2.0 stdio adapter protocol version.
const ProtocolVersion = 1

const (
	KindHarness = "harness"
	KindMux     = "mux"
)

// Capability identifies an optional adapter capability advertised by describe/probe.
type Capability string

const (
	// Harness capabilities.
	CapDiscover       Capability = "discover"
	CapTurns          Capability = "turns"
	CapLaunch         Capability = "launch"
	CapResume         Capability = "resume"
	CapIdentifyPanes  Capability = "identifyPanes"
	CapLiveState      Capability = "liveState"
	CapPermissionMode Capability = "permissionMode"
	CapExport         Capability = "export"
	CapImport         Capability = "import"

	// Mux capabilities.
	CapInventory  Capability = "inventory"
	CapFocus      Capability = "focus"
	CapOpen       Capability = "open"
	CapPlace      Capability = "place"
	CapLocations  Capability = "locations"
	CapReadScreen Capability = "readScreen"
	CapSend       Capability = "send"
	CapClose      Capability = "close"
)

// JSON-RPC 2.0 method names for the adapter stdio protocol.
const (
	MethodDescribe = "adapter/describe"
	MethodProbe    = "adapter/probe"

	MethodHarnessList              = "harness/list"
	MethodHarnessTurns             = "harness/turns"
	MethodHarnessPlanLaunch        = "harness/planLaunch"
	MethodHarnessPlanResume        = "harness/planResume"
	MethodHarnessIdentifyPanes     = "harness/identifyPanes"
	MethodHarnessObserveState      = "harness/observeState"
	MethodHarnessSetPermissionMode = "harness/setPermissionMode"
	MethodHarnessExport            = "harness/export"
	MethodHarnessImport            = "harness/import"

	MethodMuxInventory      = "mux/inventory"
	MethodMuxFocus          = "mux/focus"
	MethodMuxOpen           = "mux/open"
	MethodMuxPlace          = "mux/place"
	MethodMuxCreateLocation = "mux/createLocation"
	MethodMuxChangeLocation = "mux/changeLocation"
	MethodMuxReadScreen     = "mux/readScreen"
	MethodMuxSend           = "mux/send"
	MethodMuxClose          = "mux/close"
)

type DescribeResponse struct {
	ProtocolVersion int          `json:"protocol_version"`
	Name            string       `json:"name"`
	Version         string       `json:"version,omitempty"`
	Kinds           []string     `json:"kinds"`
	Capabilities    []Capability `json:"capabilities"`
	Description     string       `json:"description,omitempty"`
}

type ProbeResponse struct {
	Available    bool         `json:"available"`
	Product      string       `json:"product,omitempty"`
	Version      string       `json:"version,omitempty"`
	Capabilities []Capability `json:"capabilities,omitempty"`
	Reason       string       `json:"reason,omitempty"`
}

// --- Harness protocol DTOs ---

type HarnessListRequest struct {
	ConfigDir string `json:"config_dir,omitempty"`
}

type Conversation struct {
	ID            string    `json:"id"`
	Title         string    `json:"title,omitempty"`
	Name          string    `json:"name,omitempty"`
	Dir           string    `json:"dir,omitempty"`
	Model         string    `json:"model,omitempty"`
	Effort        string    `json:"effort,omitempty"`
	File          string    `json:"file,omitempty"`
	Database      string    `json:"database,omitempty"`
	Store         string    `json:"store,omitempty"`
	Parent        string    `json:"parent,omitempty"`
	Subagent      bool      `json:"subagent,omitempty"`
	Created       time.Time `json:"created,omitzero"`
	Last          time.Time `json:"last,omitzero"`
	TranscriptAt  time.Time `json:"transcript_at,omitzero"`
	TurnState     string    `json:"turn_state,omitempty"`
	TurnAt        time.Time `json:"turn_at,omitzero"`
	InTok         int       `json:"in_tok,omitempty"`
	OutTok        int       `json:"out_tok,omitempty"`
	CacheReadTok  int       `json:"cache_read_tok,omitempty"`
	CacheWriteTok int       `json:"cache_write_tok,omitempty"`
	CtxTok        int       `json:"ctx_tok,omitempty"`
	CtxWindow     int       `json:"ctx_window,omitempty"`
	Cost          float64   `json:"cost,omitempty"`
	HasCost       bool      `json:"has_cost,omitempty"`
	Bypass        bool      `json:"bypass,omitempty"`
	BypassAt      time.Time `json:"bypass_at,omitzero"`
}

type HarnessListResponse struct {
	Conversations []Conversation `json:"conversations"`
}

type HarnessTurnsRequest struct {
	ID    string `json:"id"`
	File  string `json:"file,omitempty"`
	Limit int    `json:"limit,omitempty"`
	Tools bool   `json:"tools,omitempty"`
}

type Turn struct {
	Role string    `json:"role"`
	Text string    `json:"text"`
	Time time.Time `json:"time,omitzero"`
}

type HarnessTurnsResponse struct {
	Turns []Turn `json:"turns"`
}

type PlanLaunchRequest struct {
	Dir   string   `json:"dir,omitempty"`
	Model string   `json:"model,omitempty"`
	Yolo  bool     `json:"yolo,omitempty"`
	Args  []string `json:"args,omitempty"`
}

type PlanResumeRequest struct {
	ID   string   `json:"id"`
	File string   `json:"file,omitempty"`
	Dir  string   `json:"dir,omitempty"`
	Yolo bool     `json:"yolo,omitempty"`
	Args []string `json:"args,omitempty"`
}

type LaunchPlan struct {
	Argv []string          `json:"argv"`
	Env  map[string]string `json:"env,omitempty"`
	Dir  string            `json:"dir,omitempty"`
}

type PaneInfo struct {
	ID    string `json:"id"`
	PID   int    `json:"pid,omitempty"`
	Cmd   string `json:"cmd,omitempty"`
	Agent string `json:"agent,omitempty"`
	Cwd   string `json:"cwd,omitempty"`
	Start string `json:"start,omitempty"`
	Tag   string `json:"tag,omitempty"`
}

type IdentifyPanesRequest struct {
	Panes []PaneInfo `json:"panes"`
}

type PaneMatch struct {
	PaneID    string `json:"pane_id"`
	Agent     string `json:"agent,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

type IdentifyPanesResponse struct {
	Matches []PaneMatch `json:"matches"`
}

type ObserveStateRequest struct {
	ID       string    `json:"id"`
	File     string    `json:"file,omitempty"`
	PID      int       `json:"pid,omitempty"`
	StartAt  time.Time `json:"start_at,omitzero"`
	Database string    `json:"database,omitempty"`
}

type StateObservation struct {
	Running           bool      `json:"running,omitempty"`
	TurnState         string    `json:"turn_state,omitempty"`
	TurnAt            time.Time `json:"turn_at,omitzero"`
	PendingPermission bool      `json:"pending_permission,omitempty"`
	HasYolo           bool      `json:"has_yolo,omitempty"`
	Yolo              bool      `json:"yolo,omitempty"`
	YoloAt            time.Time `json:"yolo_at,omitzero"`
}

type SetPermissionModeRequest struct {
	ID   string `json:"id"`
	File string `json:"file,omitempty"`
	Mode string `json:"mode"` // "on" (YOLO) or "off" (guarded)
}

type SetPermissionModeResponse struct {
	Applied bool   `json:"applied"`
	Message string `json:"message,omitempty"`
}

type BackupPart struct {
	Kind      string          `json:"kind"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	MIME      string          `json:"mime,omitempty"`
	Data      string          `json:"data,omitempty"`
	URL       string          `json:"url,omitempty"`
	Custom    bool            `json:"custom,omitempty"`
	Namespace string          `json:"namespace,omitempty"`
}

type BackupTokens struct {
	In         int `json:"in,omitempty"`
	Out        int `json:"out,omitempty"`
	CacheRead  int `json:"cache_read,omitempty"`
	CacheWrite int `json:"cache_write,omitempty"`
}

type BackupMessage struct {
	Role   string        `json:"role"`
	Model  string        `json:"model,omitempty"`
	Time   time.Time     `json:"time,omitzero"`
	CallID string        `json:"call_id,omitempty"`
	Tool   string        `json:"tool,omitempty"`
	Error  bool          `json:"error,omitempty"`
	Tokens *BackupTokens `json:"tokens,omitempty"`
	Parts  []BackupPart  `json:"parts"`
}

type BackupNativeFile struct {
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
}

type BackupNative struct {
	Format   string             `json:"format"`
	Version  int                `json:"version,omitempty"`
	Encoding string             `json:"encoding,omitempty"`
	Files    []BackupNativeFile `json:"files,omitempty"`
	Data     json.RawMessage    `json:"data,omitempty"`
}

type HarnessExportRequest struct {
	ID            string `json:"id"`
	File          string `json:"file,omitempty"`
	Database      string `json:"database,omitempty"`
	ConfigDir     string `json:"config_dir,omitempty"`
	IncludeNative bool   `json:"include_native,omitempty"`
}

type HarnessExportResponse struct {
	ID       string          `json:"id"`
	Dir      string          `json:"dir,omitempty"`
	Title    string          `json:"title,omitempty"`
	Model    string          `json:"model,omitempty"`
	Created  time.Time       `json:"created,omitzero"`
	Last     time.Time       `json:"last,omitzero"`
	Messages []BackupMessage `json:"messages"`
	Native   *BackupNative   `json:"native,omitempty"`
}

type HarnessImportRequest struct {
	ID         string          `json:"id,omitempty"`
	Dir        string          `json:"dir,omitempty"`
	Title      string          `json:"title,omitempty"`
	Model      string          `json:"model,omitempty"`
	Created    time.Time       `json:"created,omitzero"`
	Last       time.Time       `json:"last,omitzero"`
	Messages   []BackupMessage `json:"messages"`
	Native     *BackupNative   `json:"native,omitempty"`
	ConfigDir  string          `json:"config_dir,omitempty"`
	OnConflict string          `json:"on_conflict,omitempty"`
}

type HarnessImportResponse struct {
	ID         string `json:"id"`
	Path       string `json:"path,omitempty"`
	Database   string `json:"database,omitempty"`
	Messages   int    `json:"messages"`
	UsedNative bool   `json:"used_native,omitempty"`
}

// --- Mux protocol DTOs ---

type MuxLocation struct {
	Instance  string `json:"instance,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Session   string `json:"session,omitempty"`
	WindowID  string `json:"window_id,omitempty"`
	Window    string `json:"window,omitempty"`
}

type MuxPane struct {
	Location       MuxLocation `json:"location"`
	ID             string      `json:"id"`
	Window         string      `json:"window,omitempty"`
	Locator        string      `json:"locator,omitempty"`
	Tag            string      `json:"tag,omitempty"`
	Cmd            string      `json:"cmd,omitempty"`
	Cwd            string      `json:"cwd,omitempty"`
	PID            int         `json:"pid,omitempty"`
	Start          string      `json:"start,omitempty"`
	Agent          string      `json:"agent,omitempty"`
	AgentName      string      `json:"agent_name,omitempty"`
	AgentStatus    string      `json:"agent_status,omitempty"`
	CompletedTurns int         `json:"completed_turns,omitempty"`
	StatusAt       time.Time   `json:"status_at,omitzero"`
	OutputAt       time.Time   `json:"output_at,omitzero"`
}

type MuxInventoryResponse struct {
	Scope      string        `json:"scope"`
	Complete   bool          `json:"complete,omitempty"`
	Origin     MuxLocation   `json:"origin,omitzero"`
	OriginPane string        `json:"origin_pane,omitempty"`
	Locations  []MuxLocation `json:"locations,omitempty"`
	Panes      []MuxPane     `json:"panes"`
	ParentName string        `json:"parent_name,omitempty"`
	ChildName  string        `json:"child_name,omitempty"`
}

type MuxFocusRequest struct {
	Target   string      `json:"target,omitempty"`
	Location MuxLocation `json:"location,omitzero"`
}

type MuxFocusResponse struct {
	PaneID string `json:"pane_id,omitempty"`
}

type MuxOpenRequest struct {
	Dir       string `json:"dir,omitempty"`
	Title     string `json:"title,omitempty"`
	Command   string `json:"command"`
	SessionID string `json:"session_id,omitempty"`
	Target    string `json:"target,omitempty"`
	Focus     bool   `json:"focus,omitempty"`
}

type MuxPlaceRequest struct {
	Destination MuxLocation `json:"destination"`
	Agent       string      `json:"agent,omitempty"`
	Pane        string      `json:"pane,omitempty"`
	Title       string      `json:"title,omitempty"`
	Dir         string      `json:"dir,omitempty"`
	Command     string      `json:"command,omitempty"`
	ExactTitle  bool        `json:"exact_title,omitempty"`
}

type MuxPlaceResponse struct {
	Location MuxLocation `json:"location"`
	PaneID   string      `json:"pane_id,omitempty"`
}

type MuxCreateLocationRequest struct {
	Parent MuxLocation `json:"parent,omitzero"`
	Name   string      `json:"name"`
}

type MuxChangeLocationRequest struct {
	Location    MuxLocation `json:"location"`
	Verb        string      `json:"verb"`
	Value       string      `json:"value,omitempty"`
	Destination MuxLocation `json:"destination,omitzero"`
}

type MuxReadScreenRequest struct {
	Target string `json:"target"`
}

type MuxReadScreenResponse struct {
	Text string `json:"text"`
}

type MuxSendRequest struct {
	Target string `json:"target"`
	Text   string `json:"text"`
	Enter  bool   `json:"enter,omitempty"`
}

type MuxCloseRequest struct {
	Target string `json:"target"`
}
