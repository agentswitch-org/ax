//go:build !windows

package serve

import (
	"context"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

func (s *Server) serveRexTerminal(ctx context.Context, conn *websocket.Conn, writer *frameWriter, plan service.TerminalPlan, cols, rows uint16) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	input := terminalInputStream(ctx, cancel, conn)
	var width, height int
	var resizable bool
	err := s.svc.RunRexTerminal(ctx, plan, cols, rows, input, nil, func(frame mux.RexScreen) error {
		if frame.Cols != width || frame.Rows != height || frame.Resizable != resizable {
			typ := "pane_size"
			if width == 0 {
				typ = "meta"
			}
			width, height, resizable = frame.Cols, frame.Rows, frame.Resizable
			if err := writer.text(map[string]any{
				"type": typ, "mode": plan.Mode, "label": plan.Label, "target": plan.Target, "harness": plan.Harness,
				"cols": width, "rows": height, "resizable": resizable,
			}); err != nil {
				return err
			}
		}
		return writer.write(websocket.BinaryMessage, frame.Bytes())
	})
	if err != nil && ctx.Err() == nil {
		_ = writer.errMsg(err.Error())
	}
}
