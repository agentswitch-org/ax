package service

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
)

// SSH uses pipes, not a physical viewer: a browser must never follow /new.
// Output is raw after the handshake. Input has a big-endian byte count;
// zero introduces a pair of uint16 dimensions, including the initial size.
const managedReady = "AX-PTY-1\n"
const maxTerminalInput = 1 << 20

func readTerminalSize(r io.Reader) (uint16, uint16, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return 0, 0, err
	}
	cols, rows := binary.BigEndian.Uint16(size[:]), binary.BigEndian.Uint16(size[2:])
	if cols < 20 || cols > 400 || rows < 5 || rows > 200 {
		return 0, 0, fmt.Errorf("%w: invalid terminal dimensions", ErrInvalidInput)
	}
	return cols, rows, nil
}

// ServeManagedTerminal is the owning host's non-interactive __ax_terminal
// command. It can only open an existing generation, never resume or exec.
func ServeManagedTerminal(ctx context.Context, id, runID string, input io.Reader, output io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("%w: load config for peer_policy: %v", ErrForbidden, err)
	}
	if err := requirePeerPolicyScope(cfg, ScopeSessionInteract); err != nil {
		return err
	}
	if localKey(id) != nil || runID == "" {
		return fmt.Errorf("%w: invalid managed terminal identity", ErrInvalidInput)
	}
	cols, rows, err := readTerminalSize(input)
	if err != nil {
		return err
	}
	client, err := broker.Open(ctx, id, runID, cols, rows)
	if err != nil {
		return err
	}
	defer client.Close()
	if _, err := io.WriteString(output, managedReady); err != nil {
		return err
	}
	// The process exits on either EOF; closing the broker never signals the
	// harness. A blocked stdin read cannot delay exit when the owner changes.
	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(output, client)
		done <- err
	}()
	go func() { done <- readManagedInput(readCtx, input, client) }()
	return <-done
}

const (
	sshInputQueueFrames = 128
	sshInputQueueBytes  = 256 << 10
)

func readManagedInput(ctx context.Context, r io.Reader, client managedStream) error {
	q := NewTerminalInputQueue(sshInputQueueFrames, sshInputQueueBytes)
	readErrCh := make(chan error, 1)
	go func() {
		var buf []byte
		var header [4]byte
		for {
			if _, err := io.ReadFull(r, header[:]); err != nil {
				if errors.Is(err, io.EOF) {
					readErrCh <- nil
					q.Close()
					return
				}
				readErrCh <- err
				q.Discard()
				return
			}
			n := binary.BigEndian.Uint32(header[:])
			if n == 0 {
				cols, rows, err := readTerminalSize(r)
				if err != nil {
					readErrCh <- err
					q.Discard()
					return
				}
				q.PushResize(cols, rows)
				continue
			}
			if n > maxTerminalInput {
				readErrCh <- fmt.Errorf("%w: terminal frame too large", ErrInvalidInput)
				q.Discard()
				return
			}
			if uint32(cap(buf)) < n {
				buf = make([]byte, n)
			}
			if _, err := io.ReadFull(r, buf[:n]); err != nil {
				readErrCh <- err
				q.Discard()
				return
			}
			if !q.PushData(ctx, buf[:n]) {
				readErrCh <- ctx.Err()
				return
			}
		}
	}()
	for {
		ev, ok := q.Pop(ctx)
		if !ok {
			q.Discard()
			select {
			case err := <-readErrCh:
				return err
			default:
				return ctx.Err()
			}
		}
		if ev.Cols != 0 {
			if err := client.Resize(ev.Cols, ev.Rows); err != nil {
				q.Discard()
				return err
			}
			continue
		}
		if _, err := client.Write(ev.Data); err != nil {
			q.Discard()
			return err
		}
	}
}

type sshTerminal struct {
	io.ReadCloser
	in     io.WriteCloser
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func (p TerminalPlan) openSSH(ctx context.Context, cols, rows uint16) (*sshTerminal, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, p.Bin, p.Args...)
	cmd.Env = shell.MergeEnv(os.Environ(), nil, "TMUX", "TMUX_PANE", "AX_SERVE_TOKEN", "AX_PEER_TOKEN")
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	c := &sshTerminal{ReadCloser: out, in: in, cmd: cmd, cancel: cancel}
	context.AfterFunc(ctx, func() { out.Close(); in.Close() })
	timer := time.AfterFunc(10*time.Second, cancel)
	defer timer.Stop()
	var size [4]byte
	binary.BigEndian.PutUint16(size[:], cols)
	binary.BigEndian.PutUint16(size[2:], rows)
	var hello [len(managedReady)]byte
	if _, err = in.Write(size[:]); err == nil {
		_, err = io.ReadFull(out, hello[:])
	}
	if err != nil || string(hello[:]) != managedReady {
		c.Close()
		return nil, errors.New("peer did not confirm managed terminal; refresh the Session")
	}
	return c, nil
}

func (c *sshTerminal) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if len(data) > maxTerminalInput {
		return 0, fmt.Errorf("%w: terminal frame too large", ErrInvalidInput)
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	if _, err := c.in.Write(header[:]); err != nil {
		return 0, err
	}
	return c.in.Write(data)
}

func (c *sshTerminal) Resize(cols, rows uint16) error {
	var header [8]byte
	binary.BigEndian.PutUint16(header[4:], cols)
	binary.BigEndian.PutUint16(header[6:], rows)
	_, err := c.in.Write(header[:])
	return err
}

func (c *sshTerminal) Close() error {
	c.cancel()
	return c.cmd.Wait()
}
