//go:build windows

package relayagent

import (
	"context"

	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
)

type ptyManager struct{}

func newPTYManager() *ptyManager { return &ptyManager{} }

func (m *ptyManager) open(_ context.Context, _ *service.Service, conn *peerlink.Conn, streamID uint64, _ peerlink.PTYOpenReq) {
	_ = conn.SendFrame(peerlink.Frame{
		Type:     peerlink.FramePTYClose,
		StreamID: streamID,
		Error:    "interactive remote PTY is not supported on Windows hosts",
	})
}

func (m *ptyManager) write(uint64, []byte)          {}
func (m *ptyManager) resize(uint64, uint16, uint16) {}
func (m *ptyManager) close(uint64)                  {}
func (m *ptyManager) closeAll()                     {}
