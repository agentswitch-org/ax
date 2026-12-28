//go:build !windows

package relayagent

import (
	"context"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
)

func (lp *localPTY) runRexTerminal(ctx context.Context, svc *service.Service, conn *peerlink.Conn, streamID uint64, plan service.TerminalPlan, cols, rows uint16) {
	err := svc.RunRexTerminal(ctx, plan, cols, rows, lp.in, nil, func(frame mux.RexScreen) error {
		data := frame.Bytes()
		for len(data) > 0 {
			n := min(len(data), peerlink.MaxPTYChunkBytes)
			if err := conn.SendFrameCtx(ctx, peerlink.Frame{Type: peerlink.FramePTYData, StreamID: streamID, Data: data[:n]}); err != nil {
				return err
			}
			data = data[n:]
		}
		return nil
	})
	if ctx.Err() == nil {
		closeFrame := peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID}
		if err != nil {
			closeFrame.Error = err.Error()
		}
		_ = conn.SendFrameCtx(ctx, closeFrame)
	}
}
