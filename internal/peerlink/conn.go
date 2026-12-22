package peerlink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

const (
	defaultPingEvery   = 20 * time.Second
	defaultPongWait    = 60 * time.Second
	defaultWriteWait   = 15 * time.Second
	ptyStreamQueueSize = 256
)

var (
	ErrClosed        = errors.New("peer link closed")
	ErrStreamLimit   = errors.New("too many concurrent terminal streams")
	ErrFrameTooLarge = errors.New("peer link frame exceeds maximum size")
)

type RPCHandler func(ctx context.Context, method string, payload json.RawMessage) (any, error)
type ReportHandler func(msg ReportMsg)
type PTYOpenHandler func(ctx context.Context, streamID uint64, req PTYOpenReq)
type PTYDataHandler func(streamID uint64, data []byte)
type PTYResizeHandler func(streamID uint64, cols, rows uint16)
type PTYCloseHandler func(streamID uint64, exitCode int, errMsg string)

type PTYEvent struct {
	Data     []byte
	Closed   bool
	ExitCode int
	Error    string
}

type PTYStream struct {
	ID          uint64
	conn        *Conn
	events      chan PTYEvent
	mu          sync.Mutex
	closed      bool
	queuedBytes int
}

func (s *PTYStream) Events() <-chan PTYEvent { return s.events }

func (s *PTYStream) ConsumeBytes(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	s.queuedBytes -= n
	if s.queuedBytes < 0 {
		s.queuedBytes = 0
	}
	s.mu.Unlock()
}

func (s *PTYStream) Write(data []byte) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ErrClosed
	}
	for len(data) > 0 {
		chunk := data
		if len(chunk) > MaxPTYChunkBytes {
			chunk = chunk[:MaxPTYChunkBytes]
		}
		if err := s.conn.SendFrame(Frame{Type: FramePTYData, StreamID: s.ID, Data: chunk}); err != nil {
			return err
		}
		data = data[len(chunk):]
	}
	return nil
}

func (s *PTYStream) Resize(cols, rows uint16) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return s.conn.SendFrame(Frame{Type: FramePTYResize, StreamID: s.ID, Cols: cols, Rows: rows})
}

func (s *PTYStream) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.events)
	s.mu.Unlock()
	_ = s.conn.SendFrame(Frame{Type: FramePTYClose, StreamID: s.ID})
	s.conn.removePTYStream(s.ID)
}

func (s *PTYStream) deliver(ev PTYEvent) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if ev.Closed {
		s.closed = true
		select {
		case s.events <- ev:
		default:
		}
		close(s.events)
		s.mu.Unlock()
		return
	}
	if len(ev.Data) > MaxPTYChunkBytes || s.queuedBytes+len(ev.Data) > MaxPTYQueueBytes {
		s.closed = true
		close(s.events)
		s.mu.Unlock()
		_ = s.conn.SendFrame(Frame{Type: FramePTYClose, StreamID: s.ID, Error: "terminal stream backpressure limit exceeded"})
		s.conn.removePTYStream(s.ID)
		return
	}
	select {
	case s.events <- ev:
		s.queuedBytes += len(ev.Data)
		s.mu.Unlock()
	default:
		s.closed = true
		close(s.events)
		s.mu.Unlock()
		_ = s.conn.SendFrame(Frame{Type: FramePTYClose, StreamID: s.ID, Error: "terminal stream queue full"})
		s.conn.removePTYStream(s.ID)
	}
}

type Handlers struct {
	OnRPC          RPCHandler
	OnReport       ReportHandler
	OnTurnsChanged func(string)
	OnPTYOpen      PTYOpenHandler
	OnPTYData      PTYDataHandler
	OnPTYResize    PTYResizeHandler
	OnPTYClose     PTYCloseHandler
	PingEvery      time.Duration
	PongWait       time.Duration
}

type Conn struct {
	ws        *websocket.Conn
	writeMu   sync.Mutex
	mu        sync.Mutex
	pending   map[uint64]chan Frame
	inflight  map[uint64]context.CancelFunc
	ptyMap    map[uint64]*PTYStream
	rpcSem    chan struct{}
	nextID    atomic.Uint64
	nextPTY   atomic.Uint64
	closed    chan struct{}
	closeOnce sync.Once
	handlers  Handlers
	pingEvery time.Duration
	pongWait  time.Duration
}

func NewConn(ws *websocket.Conn, h Handlers) *Conn {
	pingEvery := h.PingEvery
	if pingEvery <= 0 {
		pingEvery = defaultPingEvery
	}
	pongWait := h.PongWait
	if pongWait <= 0 {
		pongWait = defaultPongWait
	}
	ws.SetReadLimit(MaxFrameBytes)
	c := &Conn{
		ws:        ws,
		pending:   map[uint64]chan Frame{},
		inflight:  map[uint64]context.CancelFunc{},
		ptyMap:    map[uint64]*PTYStream{},
		rpcSem:    make(chan struct{}, MaxConcurrentRPCs),
		closed:    make(chan struct{}),
		handlers:  h,
		pingEvery: pingEvery,
		pongWait:  pongWait,
	}
	return c
}

func (c *Conn) Done() <-chan struct{} { return c.closed }

func (c *Conn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closed)
		err = c.ws.Close()
		c.mu.Lock()
		for id, ch := range c.pending {
			delete(c.pending, id)
			close(ch)
		}
		cancels := make([]context.CancelFunc, 0, len(c.inflight))
		for id, cancel := range c.inflight {
			delete(c.inflight, id)
			cancels = append(cancels, cancel)
		}
		streams := make([]*PTYStream, 0, len(c.ptyMap))
		for id, st := range c.ptyMap {
			delete(c.ptyMap, id)
			streams = append(streams, st)
		}
		c.mu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		for _, st := range streams {
			st.deliver(PTYEvent{Closed: true, Error: ErrClosed.Error()})
		}
	})
	return err
}

func (c *Conn) SendFrame(f Frame) error {
	return c.SendFrameCtx(context.Background(), f)
}

func (c *Conn) SendFrameCtx(ctx context.Context, f Frame) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(data) > MaxFrameBytes {
		return fmt.Errorf("%w: %d bytes (max %d)", ErrFrameTooLarge, len(data), MaxFrameBytes)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFrameLocked(ctx, f.Type, data)
}

// Welcome registers the connection before acknowledging it, while keeping
// any RPCs from the newly published peer behind the welcome frame.
func (c *Conn) Welcome(msg WelcomeMsg, activate func() (func(), error)) (func(), error) {
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(Frame{Type: FrameWelcome, Payload: payload})
	if err != nil {
		return nil, err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	unregister, err := activate()
	if err != nil {
		return nil, err
	}
	if err := c.writeFrameLocked(context.Background(), FrameWelcome, data); err != nil {
		unregister()
		return nil, err
	}
	return unregister, nil
}

func (c *Conn) writeFrameLocked(ctx context.Context, typ string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Start the socket's write budget when we own the writer. A previous
	// slow write must not give the next RPC an already expired deadline.
	deadline := time.Now().Add(defaultWriteWait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	// Only bulk peer traffic benefits from negotiated per-message deflate.
	c.ws.EnableWriteCompression(len(data) >= 1024 && (typ == FrameReport || typ == FrameRPCRes))
	if err := c.ws.SetWriteDeadline(deadline); err != nil {
		return err
	}
	return c.ws.WriteMessage(websocket.TextMessage, data)
}

func (c *Conn) sendPing() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.SetWriteDeadline(time.Now().Add(defaultWriteWait)); err != nil {
		return err
	}
	return c.ws.WriteMessage(websocket.PingMessage, nil)
}

func (c *Conn) ReadFrame() (Frame, error) {
	_, reader, err := c.ws.NextReader()
	if err != nil {
		return Frame{}, err
	}
	// Gorilla's SetReadLimit counts compressed wire bytes. Bound decoded
	// bytes too, before allocating a JSON frame.
	raw, err := io.ReadAll(io.LimitReader(reader, MaxFrameBytes+1))
	if err != nil {
		return Frame{}, err
	}
	if len(raw) > MaxFrameBytes {
		return Frame{}, ErrFrameTooLarge
	}
	var f Frame
	if err := json.Unmarshal(raw, &f); err != nil {
		return Frame{}, err
	}
	return f, nil
}

func (c *Conn) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() { _ = c.Close() }()

	_ = c.ws.SetReadDeadline(time.Now().Add(c.pongWait))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(c.pongWait))
	})
	c.ws.SetPingHandler(func(appData string) error {
		_ = c.ws.SetReadDeadline(time.Now().Add(c.pongWait))
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		_ = c.ws.SetWriteDeadline(time.Now().Add(defaultWriteWait))
		return c.ws.WriteMessage(websocket.PongMessage, []byte(appData))
	})

	stopWatch := context.AfterFunc(runCtx, func() { _ = c.Close() })
	defer stopWatch()

	go func() {
		ticker := time.NewTicker(c.pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-c.closed:
				return
			case <-ticker.C:
				if err := c.sendPing(); err != nil {
					_ = c.Close()
					return
				}
			}
		}
	}()

	for {
		f, err := c.ReadFrame()
		if err != nil {
			return err
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(c.pongWait))
		switch f.Type {
		case FrameReport:
			if c.handlers.OnReport != nil && len(f.Payload) > 0 {
				var msg ReportMsg
				if json.Unmarshal(f.Payload, &msg) == nil {
					c.handlers.OnReport(msg)
				}
			}
		case FrameTurnsChanged:
			var id string
			if c.handlers.OnTurnsChanged != nil && json.Unmarshal(f.Payload, &id) == nil {
				c.handlers.OnTurnsChanged(id)
			}
		case FrameRPCRes:
			c.mu.Lock()
			ch, ok := c.pending[f.ID]
			if ok {
				delete(c.pending, f.ID)
			}
			c.mu.Unlock()
			if ok {
				ch <- f
			}
		case FrameRPCCancel:
			c.mu.Lock()
			cancelFn, ok := c.inflight[f.ID]
			if ok {
				delete(c.inflight, f.ID)
			}
			c.mu.Unlock()
			if ok && cancelFn != nil {
				cancelFn()
			}
		case FrameRPCReq:
			if c.handlers.OnRPC != nil {
				req := f
				select {
				case c.rpcSem <- struct{}{}:
					rpcCtx, rpcCancel := context.WithCancel(runCtx)
					c.mu.Lock()
					c.inflight[req.ID] = rpcCancel
					c.mu.Unlock()
					go func() {
						defer func() {
							<-c.rpcSem
							rpcCancel()
							c.mu.Lock()
							delete(c.inflight, req.ID)
							c.mu.Unlock()
						}()
						c.dispatchRPC(rpcCtx, req)
					}()
				default:
					_ = c.SendFrame(Frame{
						Type:      FrameRPCRes,
						ID:        req.ID,
						Error:     "too many concurrent RPC requests",
						ErrorCode: ErrCodeInternal,
					})
				}
			}
		case FramePTYOpen:
			if c.handlers.OnPTYOpen != nil {
				var req PTYOpenReq
				if err := json.Unmarshal(f.Payload, &req); err != nil {
					_ = c.SendFrame(Frame{Type: FramePTYClose, StreamID: f.StreamID, Error: err.Error()})
					continue
				}
				c.handlers.OnPTYOpen(runCtx, f.StreamID, req)
			}
		case FramePTYData:
			if len(f.Data) > MaxPTYChunkBytes {
				c.mu.Lock()
				st := c.ptyMap[f.StreamID]
				if st != nil {
					delete(c.ptyMap, f.StreamID)
				}
				c.mu.Unlock()
				if st != nil {
					st.deliver(PTYEvent{Closed: true, Error: "terminal frame exceeds chunk limit"})
				} else if c.handlers.OnPTYClose != nil {
					c.handlers.OnPTYClose(f.StreamID, -1, "terminal frame exceeds chunk limit")
				}
				_ = c.SendFrame(Frame{Type: FramePTYClose, StreamID: f.StreamID, Error: "terminal frame exceeds chunk limit"})
				continue
			}
			c.mu.Lock()
			st := c.ptyMap[f.StreamID]
			c.mu.Unlock()
			if st != nil {
				st.deliver(PTYEvent{Data: f.Data})
			} else if c.handlers.OnPTYData != nil {
				c.handlers.OnPTYData(f.StreamID, f.Data)
			}
		case FramePTYResize:
			if c.handlers.OnPTYResize != nil {
				c.handlers.OnPTYResize(f.StreamID, f.Cols, f.Rows)
			}
		case FramePTYClose:
			c.mu.Lock()
			st := c.ptyMap[f.StreamID]
			if st != nil {
				delete(c.ptyMap, f.StreamID)
			}
			c.mu.Unlock()
			if st != nil {
				st.deliver(PTYEvent{Closed: true, ExitCode: f.ExitCode, Error: f.Error})
			} else if c.handlers.OnPTYClose != nil {
				c.handlers.OnPTYClose(f.StreamID, f.ExitCode, f.Error)
			}
		}
	}
}

func (c *Conn) dispatchRPC(ctx context.Context, req Frame) {
	res, err := c.handlers.OnRPC(ctx, req.Method, req.Payload)
	// The client may have left a chat for New Session during a slow read.
	// Don't queue its abandoned transcript ahead of the host check.
	if ctx.Err() != nil {
		return
	}
	out := Frame{Type: FrameRPCRes, ID: req.ID}
	if err != nil {
		var re *RPCError
		if errors.As(err, &re) {
			out.Error = re.Message
			out.ErrorCode = re.Code
		} else {
			out.Error = err.Error()
			out.ErrorCode = ErrCodeInternal
		}
	} else if res != nil {
		raw, mErr := json.Marshal(res)
		if mErr != nil {
			out.Error = mErr.Error()
			out.ErrorCode = ErrCodeInternal
		} else {
			out.Payload = raw
		}
	}
	if err := c.SendFrameCtx(ctx, out); errors.Is(err, ErrFrameTooLarge) {
		_ = c.SendFrameCtx(ctx, Frame{
			Type:      FrameRPCRes,
			ID:        req.ID,
			Error:     err.Error(),
			ErrorCode: ErrCodeInvalidInput,
		})
	}
}

func (c *Conn) Call(ctx context.Context, method string, req any, resp any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-c.closed:
		return ErrClosed
	default:
	}
	var payload json.RawMessage
	if req != nil {
		raw, err := json.Marshal(req)
		if err != nil {
			return err
		}
		payload = raw
	}
	id := c.nextID.Add(1)
	ch := make(chan Frame, 1)
	c.mu.Lock()
	select {
	case <-c.closed:
		c.mu.Unlock()
		return ErrClosed
	default:
		c.pending[id] = ch
	}
	c.mu.Unlock()

	if err := c.SendFrameCtx(ctx, Frame{Type: FrameRPCReq, ID: id, Method: method, Payload: payload}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}

	select {
	case f, ok := <-ch:
		if !ok {
			return ErrClosed
		}
		if f.Error != "" {
			return &RPCError{Code: f.ErrorCode, Message: f.Error}
		}
		if resp != nil && len(f.Payload) > 0 {
			if err := json.Unmarshal(f.Payload, resp); err != nil {
				return fmt.Errorf("decode peer %s response: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		cancelCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.SendFrameCtx(cancelCtx, Frame{Type: FrameRPCCancel, ID: id})
		stopCancel()
		return ctx.Err()
	case <-c.closed:
		return ErrClosed
	}
}

func (c *Conn) SendReport(rep wire.Report) error {
	raw, err := json.Marshal(ReportMsg{Report: rep})
	if err != nil {
		return err
	}
	return c.SendFrame(Frame{Type: FrameReport, Payload: raw})
}

func (c *Conn) OpenPTY(req PTYOpenReq) (*PTYStream, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	streamID := c.nextPTY.Add(1)
	st := &PTYStream{
		ID:     streamID,
		conn:   c,
		events: make(chan PTYEvent, ptyStreamQueueSize),
	}
	c.mu.Lock()
	select {
	case <-c.closed:
		c.mu.Unlock()
		return nil, ErrClosed
	default:
	}
	if len(c.ptyMap) >= MaxPTYStreams {
		c.mu.Unlock()
		return nil, ErrStreamLimit
	}
	c.ptyMap[streamID] = st
	c.mu.Unlock()

	if err := c.SendFrame(Frame{Type: FramePTYOpen, StreamID: streamID, Payload: raw}); err != nil {
		c.removePTYStream(streamID)
		return nil, err
	}
	return st, nil
}

func (c *Conn) removePTYStream(id uint64) {
	c.mu.Lock()
	delete(c.ptyMap, id)
	c.mu.Unlock()
}
