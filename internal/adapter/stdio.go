package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// RPCRequest is a server-side JSON-RPC 2.0 request envelope for stdio adapters.
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError is a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return e.Message
}

// RPCResponse is a server-side JSON-RPC 2.0 response envelope for stdio adapters.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// MethodNotFoundError signals JSON-RPC -32601 from a HandlerFunc.
type MethodNotFoundError struct {
	Method string
}

func (e MethodNotFoundError) Error() string {
	return fmt.Sprintf("method %q not found", e.Method)
}

// HandlerFunc dispatches one JSON-RPC adapter method call.
type HandlerFunc func(ctx context.Context, method string, params json.RawMessage) (any, error)

// HandleRPC invokes fn and maps its return value or error into an RPCResponse.
func HandleRPC(ctx context.Context, req RPCRequest, fn HandlerFunc) RPCResponse {
	resp := RPCResponse{JSONRPC: "2.0", ID: req.ID}
	res, err := fn(ctx, req.Method, req.Params)
	if err != nil {
		var rpcErr *RPCError
		var notFound MethodNotFoundError
		switch {
		case errors.As(err, &rpcErr):
			resp.Error = rpcErr
		case errors.As(err, &notFound):
			resp.Error = &RPCError{Code: -32601, Message: notFound.Error()}
		default:
			resp.Error = &RPCError{Code: -32000, Message: err.Error()}
		}
		return resp
	}
	resp.Result = res
	return resp
}

// ServeStdio serves newline-delimited JSON-RPC 2.0 requests from r to w until EOF.
func ServeStdio(ctx context.Context, r io.Reader, w io.Writer, fn HandlerFunc) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(w)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req RPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			if encErr := enc.Encode(RPCResponse{
				JSONRPC: "2.0",
				Error:   &RPCError{Code: -32700, Message: "parse error"},
			}); encErr != nil {
				return encErr
			}
			continue
		}
		if err := enc.Encode(HandleRPC(ctx, req, fn)); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// RunCommand executes a bounded external mux CLI command and formats stderr/stdout on failure.
func RunCommand(ctx context.Context, timeout time.Duration, stdin, bin string, args ...string) (string, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("%s %s: %w", bin, strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}
