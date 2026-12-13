package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	spec Spec

	mu         sync.Mutex
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	nextID     atomic.Int64
	lastFailed time.Time
	described  bool
	desc       DescribeResponse
}

func NewClient(spec Spec) *Client {
	if spec.Timeout <= 0 {
		spec.Timeout = defaultCallTimeout
	}
	return &Client{spec: spec}
}

func (c *Client) Spec() Spec { return c.spec }

func (c *Client) HasCapability(cap Capability) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.described && slices.Contains(c.desc.Capabilities, cap)
}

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
	c.described = true
	c.desc = resp
	c.mu.Unlock()
	return resp, nil
}

func (c *Client) Probe(ctx context.Context) (ProbeResponse, error) {
	var resp ProbeResponse
	if err := c.Call(ctx, MethodProbe, map[string]any{}, &resp); err != nil {
		return ProbeResponse{}, err
	}
	return resp, nil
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

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.ensureStartedLocked(); err != nil {
		return err
	}
	id := c.nextID.Add(1)
	payload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	type callResult struct {
		resp rpcResponse
		err  error
	}
	done := make(chan callResult, 1)
	stdin := c.stdin
	stdout := c.stdout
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
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var resp rpcResponse
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				done <- callResult{err: fmt.Errorf("invalid adapter JSON: %w", err)}
				return
			}
			if resp.ID != id {
				continue
			}
			done <- callResult{resp: resp}
			return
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
	c.cmd = cmd
	c.stdin = stdin
	c.stdout = bufio.NewReaderSize(stdout, 64*1024)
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

// Pool caches active Client instances keyed by adapter name + exec signature so
// picker refreshes reuse warm subprocesses without spawning per tick.
var pool struct {
	mu      sync.Mutex
	clients map[string]*Client
}

// GetClient returns a cached Client for spec, recreating it if spec.Exec changed.
func GetClient(spec Spec) *Client {
	key := spec.Name + "\x00" + strings.Join(spec.Exec, "\x00")
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.clients == nil {
		pool.clients = map[string]*Client{}
	}
	if c, ok := pool.clients[key]; ok {
		return c
	}
	// Close any older client registered under the same name with different exec.
	prefix := spec.Name + "\x00"
	for oldKey, oldClient := range pool.clients {
		if strings.HasPrefix(oldKey, prefix) {
			_ = oldClient.Close()
			delete(pool.clients, oldKey)
		}
	}
	c := NewClient(spec)
	pool.clients[key] = c
	return c
}

// CloseAll terminates all pooled external adapter helper processes.
func CloseAll() {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for k, c := range pool.clients {
		_ = c.Close()
		delete(pool.clients, k)
	}
}
