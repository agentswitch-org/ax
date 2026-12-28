package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/live"
)

var (
	ErrPromptChanged   = errors.New("no matching active prompt; inspect the Session again")
	ErrResponseUnknown = errors.New("prompt response delivery is uncertain; inspect the Session before retrying")
)

type SessionPrompt struct {
	ID        string   `json:"id"`
	Challenge string   `json:"challenge"`
	Kind      string   `json:"kind"`
	Action    string   `json:"action"`
	Resources []string `json:"resources"`
	Choices   []string `json:"choices"`
}

type PromptResponse struct {
	RunID     string `json:"run_id"`
	PromptID  string `json:"prompt_id"`
	Challenge string `json:"challenge"`
	Choice    string `json:"choice"`
}

type ResponseReceipt struct {
	OK       bool   `json:"ok"`
	RunID    string `json:"run_id"`
	PromptID string `json:"prompt_id"`
	Choice   string `json:"choice"`
}

// Respond addresses a one-shot native request, never the current screen or
// permission mode. The native server atomically consumes the request ID; a
// concurrent answer from another viewer cannot spill into the next prompt.
func (s *Service) Respond(ctx context.Context, key string, reply PromptResponse) (ResponseReceipt, error) {
	var zero ResponseReceipt
	host, id, err := inspectKey(key)
	if err != nil {
		return zero, err
	}
	if reply.RunID == "" || reply.PromptID == "" || reply.Challenge == "" || reply.Choice != "once" && reply.Choice != "reject" {
		return zero, fmt.Errorf("%w: run_id, prompt_id, challenge and choice (once or reject) required", ErrInvalidInput)
	}
	if host != "" {
		return zero, ErrPromptChanged
	}
	unlock := s.lockSession(id)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	info, ok := broker.Lookup(id)
	if !ok || info.ID != id || info.RunID != reply.RunID {
		return zero, ErrPromptChanged
	}
	prompt, server := openCodePrompt(ctx, info)
	if prompt == nil || prompt.ID != reply.PromptID || prompt.Challenge != reply.Challenge {
		return zero, ErrPromptChanged
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	body := `{"decision":"` + reply.Choice + `"}`
	status := server.request(ctx, "/api/session/"+id+"/permission/"+prompt.ID+"/reply", body, nil)
	switch status {
	case http.StatusNoContent:
		return ResponseReceipt{true, info.RunID, prompt.ID, reply.Choice}, nil
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict:
		return zero, ErrPromptChanged
	default:
		return zero, ErrResponseUnknown
	}
}

// OpenCode v2 Service.discover registration. Never start a daemon, accept a
// caller-supplied endpoint, use a proxy, follow redirects or forward AX auth.
type openCodeService struct {
	ID, URL, Version, Password string
	PID                        int
}

var openCodeHTTP = &http.Transport{IdleConnTimeout: 10 * time.Second, MaxResponseHeaderBytes: 32 << 10}
var permissionID = regexp.MustCompile(`^per[A-Za-z0-9_-]{1,128}$`)

func (server openCodeService) request(ctx context.Context, path, body string, result any) int {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(body))
	if err != nil {
		return 0
	}
	if server.Password != "" {
		req.SetBasicAuth("opencode", server.Password)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := openCodeHTTP.RoundTrip(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	if result != nil && res.StatusCode == http.StatusOK {
		data, err := io.ReadAll(io.LimitReader(res.Body, 256<<10+1))
		if err != nil || len(data) > 256<<10 || json.Unmarshal(data, result) != nil {
			return 0
		}
	}
	return res.StatusCode
}

func registeredOpenCode(ctx context.Context) (openCodeService, bool) {
	var server openCodeService
	path := filepath.Join(filepath.Dir(axdir.StatePath()), "opencode", "service.json")
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 16<<10 || st.Mode().Perm()&0077 != 0 {
		return server, false
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &server) != nil || server.PID <= 1 || server.ID == "" || !strings.HasPrefix(server.Version, "2.") {
		return server, false
	}
	start := live.ProcessStartedAt(server.PID)
	if start.IsZero() || st.ModTime().Before(start) {
		return server, false
	}
	u, err := url.Parse(server.URL)
	if err != nil || u.Scheme != "http" || u.User != nil || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return server, false
	}
	server.URL = "http://" + u.Host
	var info struct {
		PID     int
		Version string
	}
	ok := server.request(ctx, "/api/info", "", &info) == http.StatusOK && info.PID == server.PID && info.Version == server.Version
	return server, ok
}

func openCodePrompt(ctx context.Context, run broker.Info) (*SessionPrompt, openCodeService) {
	var none openCodeService
	if os.Getenv("AX_OPENCODE_RESPOND") != "1" || run.Format != "opencode" || run.RunID == "" {
		return nil, none
	}
	// A launch ID alone is not evidence that this TUI is on the Session.
	if active, seen := live.OpenCodeRoute(run.PID); !seen || active != run.ID {
		return nil, none
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	server, ok := registeredOpenCode(ctx)
	if !ok {
		return nil, none
	}
	var pending struct{ Data []json.RawMessage }
	if server.request(ctx, "/api/session/"+run.ID+"/permission", "", &pending) != http.StatusOK || len(pending.Data) != 1 {
		return nil, none
	}
	var p struct {
		ID, SessionID, Action string
		Resources             []string
	}
	raw := pending.Data[0]
	if json.Unmarshal(raw, &p) != nil || p.SessionID != run.ID || !permissionID.MatchString(p.ID) || p.Action == "" || p.Resources == nil {
		return nil, none
	}
	// Bind the entire request (including hidden metadata), service instance,
	// Session and run. Only the safe permission summary leaves the host.
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00%s\x00%s\x00", server.ID, server.URL, run.ID, run.RunID)
	hash.Write(raw)
	// Discovery and permission reads can span a run change or a trip to
	// the home screen. Neither a stale challenge nor a reply is safe then.
	if fresh, ok := broker.Lookup(run.ID); !ok || fresh.ID != run.ID || fresh.RunID != run.RunID || fresh.PID != run.PID {
		return nil, none
	}
	if active, seen := live.OpenCodeRoute(run.PID); !seen || active != run.ID {
		return nil, none
	}
	return &SessionPrompt{ID: p.ID, Challenge: fmt.Sprintf("%x", hash.Sum(nil)), Kind: "permission", Action: p.Action, Resources: p.Resources, Choices: []string{"once", "reject"}}, server
}

// CheckOpenCodePendingPrompts fails closed unless a live local managed
// OpenCode Session's active route and pending-prompt state can be proved clear.
// When OpenCode v2 service.json is present, it must validate and report HTTP
// 200 with zero pending prompts. When service.json is absent, an idle native
// feed phase is required to prove no permission prompt is outstanding.
func CheckOpenCodePendingPrompts(ctx context.Context, run broker.Info, feedPhase string) error {
	if run.Format != "opencode" {
		return nil
	}
	if run.RunID == "" || run.ID == "" || run.PID <= 1 {
		return errors.New("cannot verify OpenCode supervisor identity; refusing upgrade")
	}
	if active, seen := live.OpenCodeRoute(run.PID); !seen || active != run.ID {
		return errors.New("cannot verify OpenCode active conversation route; refusing upgrade")
	}
	path := filepath.Join(filepath.Dir(axdir.StatePath()), "opencode", "service.json")
	_, statErr := os.Lstat(path)
	if statErr != nil {
		if !os.IsNotExist(statErr) {
			return fmt.Errorf("cannot inspect OpenCode service registration: %w", statErr)
		}
		if feedPhase != "idle" {
			return errors.New("cannot verify OpenCode pending prompts (no verified service.json and native feed is not idle)")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	server, ok := registeredOpenCode(ctx)
	if !ok {
		return errors.New("cannot verify OpenCode v2 service registration to check pending prompts")
	}
	var pending struct {
		Data []json.RawMessage `json:"data"`
	}
	status := server.request(ctx, "/api/session/"+run.ID+"/permission", "", &pending)
	if status != http.StatusOK || pending.Data == nil {
		return errors.New("cannot verify OpenCode pending permission prompts from service API")
	}
	if len(pending.Data) > 0 {
		return errors.New("OpenCode has an active permission prompt")
	}
	return nil
}
