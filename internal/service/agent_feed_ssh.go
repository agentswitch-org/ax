package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/shell"
)

const feedHello = "AX-FEED-1 "

// ServeAgentFeed is the non-interactive __ax_feed endpoint. Identify this
// host before receiving any Session keys, then answer one line per request.
func ServeAgentFeed(ctx context.Context, input io.Reader, output io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(output, feedHello+axdir.LoadOrCreateNodeID(cfg.NodeID)); err != nil {
		return err
	}
	scan := bufio.NewScanner(input)
	enc := json.NewEncoder(output)
	for scan.Scan() {
		var req peerlink.AgentFeedReq
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
			return err
		}
		res, err := ReadLocalAgentFeed(ctx, req)
		if err != nil {
			return err
		}
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
	return scan.Err()
}

type feedPipe struct {
	cmd      *exec.Cmd
	in       io.WriteCloser
	out      io.ReadCloser
	scan     *bufio.Scanner
	verified bool
}

func openFeedPipe(h config.Host) (*feedPipe, error) {
	remote, err := remoteAXCommand(h, false, "__ax_feed")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(remote.bin, remote.args...)
	cmd.Env = shell.MergeEnv(os.Environ(), nil, "TMUX", "TMUX_PANE", "AX_SERVE_TOKEN", "AX_PEER_TOKEN")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	scan := bufio.NewScanner(out)
	scan.Buffer(nil, 6*maxFeedBytes+8192) // worst-case JSON escaping
	return &feedPipe{cmd: cmd, in: in, out: out, scan: scan}, nil
}

func (p *feedPipe) read(ctx context.Context, node string, req peerlink.AgentFeedReq, res *peerlink.AgentFeedRes) error {
	stop := context.AfterFunc(ctx, func() {
		p.out.Close()
		p.in.Close()
	})
	defer stop()
	if !p.verified {
		if !p.scan.Scan() || p.scan.Text() != feedHello+node {
			return errors.New("unverified feed owner")
		}
		p.verified = true
	}
	if err := json.NewEncoder(p.in).Encode(req); err != nil {
		return err
	}
	if !p.scan.Scan() {
		return io.ErrUnexpectedEOF
	}
	if err := json.Unmarshal(p.scan.Bytes(), res); err != nil {
		return err
	}
	return ctx.Err()
}

func (p *feedPipe) close() {
	p.in.Close()
	p.out.Close()
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
}
