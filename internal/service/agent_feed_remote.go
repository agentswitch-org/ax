package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/peerlink"
)

const (
	maxRemoteFeeds = 32
	feedReuse      = 150 * time.Millisecond
	feedIdle       = 10 * time.Second
)

// A request starts at most one read per owner and generation, shared even if
// its first waiter leaves. No background polling; idle pipes and data expire.
type feedCache struct {
	mu      sync.Mutex
	entries map[feedKey]*feedEntry
}

type feedEntry struct {
	call   *feedCall
	next   time.Time
	expiry *time.Timer
	pipe   *feedPipe // owned by the single in-flight read until expiry
}

type feedCall struct {
	done chan struct{}
	v    *agentfeed.Snapshot
	err  error
}

func (c *feedCache) read(ctx context.Context, key feedKey) (*agentfeed.Snapshot, error) {
	c.mu.Lock()
	e := c.entries[key]
	if e == nil {
		if len(c.entries) >= maxRemoteFeeds {
			c.mu.Unlock()
			return nil, errors.New("too many active peer feeds")
		}
		if c.entries == nil {
			c.entries = make(map[feedKey]*feedEntry)
		}
		e = &feedEntry{}
		c.entries[key] = e
	}
	if e.call == nil || e.expiry != nil && !time.Now().Before(e.next) {
		var previous *agentfeed.Snapshot
		if e.call != nil {
			e.expiry.Stop()
			e.expiry = nil
			previous = e.call.v
		}
		e.call = &feedCall{done: make(chan struct{})}
		go c.fetch(key, e, e.call, previous)
	}
	call := e.call
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		return call.v, call.err
	}
}

func (c *feedCache) fetch(key feedKey, e *feedEntry, call *feedCall, previous *agentfeed.Snapshot) {
	ctx, cancel := context.WithTimeout(context.Background(), peerFetchTimeout)
	defer cancel()
	call.v, call.err = e.fetch(ctx, key, previous)
	reuse := feedReuse
	if call.err != nil {
		// A broken transport must never become an SSH launch loop.
		reuse = peerFetchTimeout
		if e.pipe != nil {
			e.pipe.close()
			e.pipe = nil
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e.next = time.Now().Add(reuse)
	e.expiry = time.AfterFunc(feedIdle, func() {
		c.mu.Lock()
		if e.call != call {
			c.mu.Unlock()
			return
		}
		delete(c.entries, key)
		c.mu.Unlock()
		if e.pipe != nil {
			e.pipe.close()
		}
	})
	close(call.done)
}

func (e *feedEntry) fetch(ctx context.Context, key feedKey, previous *agentfeed.Snapshot) (*agentfeed.Snapshot, error) {
	req := peerlink.AgentFeedReq{SessionID: key.id, RunID: key.run}
	if previous != nil {
		req.Revision = previous.Revision
	}
	var res peerlink.AgentFeedRes
	var err error
	if key.conn != nil {
		err = key.conn.Call(ctx, peerlink.MethodAgentFeed, req, &res)
	} else {
		if e.pipe == nil {
			e.pipe, err = openFeedPipe(key.ssh)
		}
		if err == nil {
			err = e.pipe.read(ctx, key.node, req, &res)
		}
	}
	if err != nil {
		// Never forward arbitrary peer diagnostics into another client.
		return nil, errors.New("peer feed unavailable")
	}
	if res.Unchanged {
		if previous == nil || res.Snapshot != nil {
			return nil, errors.New("unexpected peer feed revision")
		}
		return previous, nil
	}
	if res.Snapshot != nil && !validFeedSnapshot(*res.Snapshot, key.id, key.run) {
		return nil, errors.New("invalid peer feed snapshot")
	}
	return res.Snapshot, nil
}
