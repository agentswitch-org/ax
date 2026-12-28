//go:build windows

package relayagent

import (
	"context"

	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
)

type ptyManager struct{}

func newPTYManager(_ string) *ptyManager { return &ptyManager{} }

func (m *ptyManager) open(_ context.Context, svc *service.Service, conn *peerlink.Conn, streamID uint64, req peerlink.PTYOpenReq) {
	if err := checkPTYOpenPolicy(svc, req); err != nil {
		_ = conn.SendFrame(peerlink.Frame{
			Type:     peerlink.FramePTYClose,
			StreamID: streamID,
			Error:    err.Error(),
		})
		return
	}
	_ = conn.SendFrame(peerlink.Frame{
		Type:     peerlink.FramePTYClose,
		StreamID: streamID,
		Error:    "interactive browser PTY is not supported on Windows peers",
	})
}

func (m *ptyManager) write(uint64, []byte)          {}
func (m *ptyManager) resize(uint64, uint16, uint16) {}
func (m *ptyManager) close(uint64)                  {}
func (m *ptyManager) closeAll()                     {}
