package browserproto

import "encoding/json"

// ClientMessageType enumerates allowed Browser -> Console WebSocket text commands (§6.2 / §7.4).
type ClientMessageType string

const (
	MsgPointer        ClientMessageType = "pointer"
	MsgWheel          ClientMessageType = "wheel"
	MsgKey            ClientMessageType = "key"
	MsgIME            ClientMessageType = "ime"
	MsgNavigate       ClientMessageType = "navigate"
	MsgTab            ClientMessageType = "tab"
	MsgResize         ClientMessageType = "resize"
	MsgContinue       ClientMessageType = "continue"
	MsgDialogResponse ClientMessageType = "dialogResponse"
	MsgClipboardCopy  ClientMessageType = "clipboardCopy"
	MsgClipboardPaste ClientMessageType = "clipboardPaste"
	MsgCancelTransfer ClientMessageType = "cancelTransfer"
	MsgFrameAck       ClientMessageType = "frameAck"
	MsgPing           ClientMessageType = "ping"
)

// ClientMessage is the strictly-typed envelope sent from BrowserWorkspace to Console over WSS.
type ClientMessage struct {
	Type  ClientMessageType `json:"type"`
	TabID string            `json:"tabId,omitempty"`
	Epoch uint64            `json:"epoch,omitempty"`
	Seq   uint64            `json:"seq,omitempty"`

	// Pointer / Wheel fields
	Action    string  `json:"action,omitempty"` // down|up|move|back|forward|reload|stop|home|go|new|activate|close
	Button    int     `json:"button,omitempty"` // 0=left, 1=middle, 2=right
	Buttons   int     `json:"buttons,omitempty"`
	ClickCnt  int     `json:"clickCount,omitempty"`
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
	DeltaX    float64 `json:"deltaX,omitempty"`
	DeltaY    float64 `json:"deltaY,omitempty"`
	Modifiers int     `json:"modifiers,omitempty"` // bitmask: 1=Alt, 2=Ctrl, 4=Meta, 8=Shift

	// Keyboard / IME / Clipboard fields
	Key        string `json:"key,omitempty"`
	Code       string `json:"code,omitempty"`
	Text       string `json:"text,omitempty"`
	KeyCode    int    `json:"windowsVirtualKeyCode,omitempty"`
	AutoRepeat bool   `json:"autoRepeat,omitempty"`

	// Navigation / Viewport fields
	URL      string    `json:"url,omitempty"`
	Viewport *Viewport `json:"viewport,omitempty"`
	Zoom     float64   `json:"zoom,omitempty"`

	// Dialog / Transfer fields
	DialogID   string `json:"dialogId,omitempty"`
	Accept     bool   `json:"accept,omitempty"`
	PromptText string `json:"promptText,omitempty"`
	TransferID string `json:"transferId,omitempty"`
}

// ServerEventType enumerates Console -> Browser WebSocket text events (§6.2).
type ServerEventType string

const (
	EvtReady       ServerEventType = "ready"
	EvtTabs        ServerEventType = "tabs"
	EvtDialog      ServerEventType = "dialog"
	EvtIdleWarning ServerEventType = "idleWarning"
	EvtTransfer    ServerEventType = "transfer"
	EvtClipboard   ServerEventType = "clipboard"
	EvtFileChooser ServerEventType = "fileChooser"
	EvtNotice      ServerEventType = "notice"
	EvtError       ServerEventType = "error"
	EvtClosed      ServerEventType = "closed"
	EvtPong        ServerEventType = "pong"
)

// TabState is the sanitized representation of a single remote tab (§7.1).
// DisplayURL exposes only origin + path (credentials, query, and fragment stripped).
type TabState struct {
	TabID      string `json:"tabId"`
	Title      string `json:"title"`
	DisplayURL string `json:"displayUrl"`
	IsPlainHTTP bool  `json:"isPlainHttp,omitempty"`
	CanBack    bool   `json:"canBack"`
	CanForward bool   `json:"canForward"`
	Loading    bool   `json:"loading"`
	Active     bool   `json:"active"`
}

// DialogInfo describes a remote JS alert/confirm/prompt/beforeunload modal (§7.1).
type DialogInfo struct {
	DialogID      string `json:"dialogId"`
	TabID         string `json:"tabId"`
	Kind          string `json:"kind"` // alert|confirm|prompt|beforeunload
	Origin        string `json:"origin"`
	Message       string `json:"message"`
	DefaultPrompt string `json:"defaultPrompt,omitempty"`
}

// IdleWarningInfo tells the workspace to overlay the idle-countdown prompt (§5.4).
type IdleWarningInfo struct {
	DeadlineUnixMs int64 `json:"deadlineUnixMs"`
	RemainingSec   int   `json:"remainingSec"`
}

// TransferInfo reports controlled upload/download progress (§8).
type TransferInfo struct {
	TransferID string `json:"transferId"`
	Direction  string `json:"direction"` // upload|download
	Stage      string `json:"stage"`     // uploading|delivered|downloading|ready|cancelled|failed
	Filename   string `json:"filename"`
	BytesDone  int64  `json:"bytesDone"`
	BytesTotal int64  `json:"bytesTotal,omitempty"` // 0 when unknown
	Message    string `json:"message,omitempty"`
}

// FileChooserInfo notifies the workspace that a remote page opened a file chooser (§8).
type FileChooserInfo struct {
	ChooserID string   `json:"chooserId"`
	TabID     string   `json:"tabId"`
	Epoch     uint64   `json:"epoch"`
	Accept    []string `json:"accept,omitempty"`
	MaxBytes  int64    `json:"maxBytes"`
}

// ServerEvent is sent from Console to BrowserWorkspace over WSS.
type ServerEvent struct {
	Type         ServerEventType  `json:"type"`
	SessionID    string           `json:"sessionId,omitempty"`
	SiteID       string           `json:"siteId,omitempty"`
	Epoch        uint64           `json:"epoch,omitempty"`
	ActiveTabID  string           `json:"activeTabId,omitempty"`
	Viewport     *Viewport        `json:"viewport,omitempty"`
	Capabilities *Capabilities    `json:"capabilities,omitempty"`
	Tabs         []TabState       `json:"tabs,omitempty"`
	Dialog       *DialogInfo      `json:"dialog,omitempty"`
	IdleWarning  *IdleWarningInfo `json:"idleWarning,omitempty"`
	Transfer     *TransferInfo    `json:"transfer,omitempty"`
	FileChooser  *FileChooserInfo `json:"fileChooser,omitempty"`
	Text         string           `json:"text,omitempty"`
	Error        *ErrorPayload    `json:"error,omitempty"`
	Reason       string           `json:"reason,omitempty"`
}

// IPCKind enumerates strictly allowed Console <-> Worker Unix-socket message kinds (§6.2).
// Raw CDP commands, arbitrary scripts, CLI flags, and host paths are forbidden.
type IPCKind string

const (
	IPCHello          IPCKind = "hello"
	IPCCheck          IPCKind = "check"
	IPCOpen           IPCKind = "open"
	IPCInput          IPCKind = "input"
	IPCNavigate       IPCKind = "navigate"
	IPCTab            IPCKind = "tab"
	IPCResize         IPCKind = "resize"
	IPCContinue       IPCKind = "continue"
	IPCDialogResponse IPCKind = "dialogResponse"
	IPCCopy           IPCKind = "copy"
	IPCPaste          IPCKind = "paste"
	IPCUploadBind     IPCKind = "uploadBind"
	IPCCancelTransfer IPCKind = "cancelTransfer"
	IPCClose          IPCKind = "close"
	IPCFrame          IPCKind = "frame"
	IPCEvent          IPCKind = "event"
	IPCLeaseRenew     IPCKind = "leaseRenew"
)

// IPCEnvelope wraps every message exchanged on the Unix domain socket.
// For IPCFrame messages, BinaryFrame holds the encoded §7.2 binary frame.
type IPCEnvelope struct {
	ProtocolVersion int             `json:"protocolVersion"`
	RequestID       string          `json:"requestId,omitempty"`
	Kind            IPCKind         `json:"kind"`
	SiteID          string          `json:"siteId,omitempty"`
	PolicyDigest    string          `json:"policyDigest,omitempty"`
	WorkerSessionID string          `json:"workerSessionId,omitempty"`
	Payload         json.RawMessage `json:"payload,omitempty"`
	BinaryFrame     []byte          `json:"binaryFrame,omitempty"`
	Error           *ErrorPayload   `json:"error,omitempty"`
}

// HelloPayload is exchanged immediately after SO_PEERCRED verification (§2.1 / §3.2).
type HelloPayload struct {
	ProtocolVersion int          `json:"protocolVersion"`
	SiteID          string       `json:"siteId"`
	PolicyDigest    string       `json:"policyDigest"`
	BrowserVersion  string       `json:"browserVersion,omitempty"`
	CheckedAtUnixMs int64        `json:"checkedAtUnixMs,omitempty"`
	Capabilities    Capabilities `json:"capabilities"`
	ActiveSessions  int          `json:"activeSessions,omitempty"`
}

// OpenSessionPayload asks the Worker to launch an isolated Chromium instance for one session.
type OpenSessionPayload struct {
	WorkerSessionID string   `json:"workerSessionId"`
	TraceID         string   `json:"traceId"`
	Viewport        Viewport `json:"viewport"`
	MaxTabs         int      `json:"maxTabs"`
	LeaseTTLSeconds int      `json:"leaseTtlSeconds"`
}
