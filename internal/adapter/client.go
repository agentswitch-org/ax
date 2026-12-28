package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
)

const (
	defaultCallTimeout = 5 * time.Second
	maxLineBytes       = 16 << 20
	restartCooldown    = 2 * time.Second
)

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("adapter rpc error (%d): %s", e.Code, e.Message)
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Spec describes an explicitly enabled external adapter subprocess.
type Spec struct {
	Name    string
	Exec    []string
	Env     map[string]string
	Timeout time.Duration
}

// Client manages a reusable, lazily-started JSON-RPC 2.0 subprocess over stdio.
// Calls are serialized over a single pipe pair with per-call context deadlines,
// stderr forwarded to axlog, and automatic recovery if the helper exits.
type Client struct {
	spec       Spec
	mu         sync.Mutex
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	nextID     atomic.Int64
	lastFailed time.Time
	described  bool
	desc       DescribeResponse
	retired    bool
}

func (spec Spec) clone() Spec {
	spec.Exec = slices.Clone(spec.Exec)
	spec.Env = maps.Clone(spec.Env)
	return spec
}

func NewClient(spec Spec) *Client {
	if spec.Timeout <= 0 {
		spec.Timeout = defaultCallTimeout
	}
	return &Client{spec: spec.clone()}
}

func (c *Client) Spec() Spec { return c.spec.clone() }

func (c *Client) Describe(ctx context.Context) (DescribeResponse, error) {
	c.mu.Lock()
	if c.described {
		d := c.desc
		c.mu.Unlock()
		return d, nil
	}
	c.mu.Unlock()

	var resp DescribeResponse
	if err := c.Call(ctx, MethodDescribe, map[string]any{"protocol_version": ProtocolVersion}, &resp); err != nil {
		return DescribeResponse{}, err
	}
	if resp.ProtocolVersion != ProtocolVersion {
		return DescribeResponse{}, fmt.Errorf("adapter %q protocol version %d unsupported (want %d)", c.spec.Name, resp.ProtocolVersion, ProtocolVersion)
	}
	c.mu.Lock()
	c.described, c.desc = true, resp
	c.mu.Unlock()
	return resp, nil
}

func (c *Client) Probe(ctx context.Context) (ProbeResponse, error) {
	var resp ProbeResponse
	return resp, c.Call(ctx, MethodProbe, map[string]any{}, &resp)
}

func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	if len(c.spec.Exec) == 0 {
		return fmt.Errorf("adapter %q has empty exec command", c.spec.Name)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.spec.Timeout)
		defer cancel()
	}

	// A mux may hold a client past eviction. Rejoin the pool rather than
	// starting a helper that CloseAll can no longer reach.
	c.mu.Lock()
	for c.retired {
		c.mu.Unlock()
		c = GetClient(c.spec)
		c.mu.Lock()
	}
	defer c.mu.Unlock()

	if err := c.ensureStartedLocked(); err != nil {
		return err
	}
	id := c.nextID.Add(1)
	payload, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	type callResult struct {
		resp rpcResponse
		err  error
	}
	done := make(chan callResult, 1)
	stdin, stdout := c.stdin, c.stdout
	go func() {
		if _, err := stdin.Write(payload); err != nil {
			done <- callResult{err: err}
			return
		}
		for {
			line, err := readBoundedLine(stdout, maxLineBytes)
			if err != nil {
				done <- callResult{err: err}
				return
			}
			if line = strings.TrimSpace(line); line == "" {
				continue
			}
			var resp rpcResponse
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				done <- callResult{err: fmt.Errorf("invalid adapter JSON: %w", err)}
				return
			}
			if resp.ID == id {
				done <- callResult{resp: resp}
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		c.killLocked()
		c.lastFailed = time.Now()
		return fmt.Errorf("adapter %q %s: %w", c.spec.Name, method, ctx.Err())
	case res := <-done:
		if res.err != nil {
			c.killLocked()
			c.lastFailed = time.Now()
			return fmt.Errorf("adapter %q %s: %w", c.spec.Name, method, res.err)
		}
		if res.resp.Error != nil {
			return res.resp.Error
		}
		if out != nil && len(res.resp.Result) > 0 {
			if err := json.Unmarshal(res.resp.Result, out); err != nil {
				return fmt.Errorf("adapter %q %s decode result: %w", c.spec.Name, method, err)
			}
		}
		return nil
	}
}

func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.killLocked()
	return nil
}

func (c *Client) ensureStartedLocked() error {
	if c.cmd != nil && c.stdin != nil && c.stdout != nil {
		return nil
	}
	if !c.lastFailed.IsZero() && time.Since(c.lastFailed) < restartCooldown {
		return fmt.Errorf("adapter %q recently failed; cooling down", c.spec.Name)
	}
	cmd := exec.Command(c.spec.Exec[0], c.spec.Exec[1:]...)
	if len(c.spec.Env) > 0 {
		env := os.Environ()
		for k, v := range c.spec.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		c.lastFailed = time.Now()
		return fmt.Errorf("start adapter %q: %w", c.spec.Name, err)
	}
	name := c.spec.Name
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			axlog.Printf("adapter[%s]: %s", name, sc.Text())
		}
	}()
	c.cmd, c.stdin, c.stdout = cmd, stdin, bufio.NewReaderSize(stdout, 64*1024)
	return nil
}

func (c *Client) killLocked() {
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	if c.cmd != nil {
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		_ = c.cmd.Wait()
		c.cmd = nil
	}
	c.stdout = nil
}

func readBoundedLine(r *bufio.Reader, limit int) (string, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return "", err
		}
		if len(buf)+len(chunk) > limit {
			return "", errors.New("adapter response exceeds size limit")
		}
		buf = append(buf, chunk...)
		if !isPrefix {
			return string(buf), nil
		}
	}
}

// Bound warm helpers across config reloads. A small most-recent-first list
// lets us compare specs directly without serializing argv or environment keys.
const maxPooledClients = 16

var pool struct {
	mu      sync.Mutex
	clients []*Client
}

// GetClient reuses only an identical spec, never evicting by name.
func GetClient(spec Spec) *Client {
	if spec.Timeout <= 0 {
		spec.Timeout = defaultCallTimeout
	}
	pool.mu.Lock()
	for i, c := range pool.clients {
		if c.spec.Name == spec.Name && c.spec.Timeout == spec.Timeout &&
			slices.Equal(c.spec.Exec, spec.Exec) && maps.Equal(c.spec.Env, spec.Env) {
			copy(pool.clients[1:i+1], pool.clients[:i])
			pool.clients[0] = c
			pool.mu.Unlock()
			return c
		}
	}
	c := NewClient(spec)
	var old *Client
	if len(pool.clients) == maxPooledClients {
		old = pool.clients[maxPooledClients-1]
		pool.clients = pool.clients[:maxPooledClients-1]
	}
	pool.clients = slices.Insert(pool.clients, 0, c)
	pool.mu.Unlock()
	if old != nil {
		old.retire()
	}
	return c
}

// Wait for any in-flight RPC without holding the pool lock.
func (c *Client) retire() {
	c.mu.Lock()
	c.retired = true
	c.killLocked()
	c.mu.Unlock()
}

// CloseAll terminates all pooled external adapter helper processes.
func CloseAll() {
	pool.mu.Lock()
	clients := pool.clients
	pool.clients = nil
	pool.mu.Unlock()
	for _, c := range clients {
		c.retire()
	}
}
