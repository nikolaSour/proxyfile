package main

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type poolOptions struct {
	size, workers int
	maxAge        time.Duration
	checkInterval time.Duration
	retryDelay    time.Duration
}

func defaultPoolOptions() poolOptions {
	return poolOptions{PoolSize, PoolWorkers, IdleMaxAge, PoolCheckInterval, RefillRetryDelay}
}

type idleConn struct {
	conn       net.Conn
	born       time.Time
	generation uint64
}

type pool struct {
	ctx     context.Context
	cancel  context.CancelFunc
	options poolOptions
	dial    func(context.Context, upstream) (net.Conn, error)

	mu         sync.Mutex
	server     *upstream
	generation uint64
	idle       []idleConn
	pending    int
	closed     bool
	handlers   map[net.Conn]net.Conn // 只保留正在处理的连接；完成时必定移除。
	workers    sync.WaitGroup
	requests   sync.WaitGroup

	prepared  atomic.Uint64
	served    atomic.Uint64
	misses    atomic.Uint64
	errors    atomic.Uint64
	upBytes   atomic.Uint64
	downBytes atomic.Uint64
}

func newPool(ctx context.Context, server *upstream, options poolOptions) *pool {
	ctx, cancel := context.WithCancel(ctx)
	return &pool{ctx: ctx, cancel: cancel, options: options, dial: authenticate,
		server: server, idle: make([]idleConn, 0, options.size), handlers: make(map[net.Conn]net.Conn)}
}

func (p *pool) start() {
	for i := 0; i < p.options.workers; i++ {
		p.workers.Add(1)
		go func() { defer p.workers.Done(); p.fill() }()
	}
}

// 调用方持有 p.mu；清掉底层切片中的引用，避免已关闭连接继续被保留。
func (p *pool) expireLocked(now time.Time) {
	fresh := p.idle[:0]
	for _, item := range p.idle {
		if now.Sub(item.born) >= p.options.maxAge || item.generation != p.generation {
			item.conn.Close()
		} else {
			fresh = append(fresh, item)
		}
	}
	clear(p.idle[len(fresh):])
	p.idle = fresh
}

func (p *pool) update(server *upstream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if (p.server == nil && server == nil) || (p.server != nil && server != nil && *p.server == *server) {
		return
	}
	p.server = server
	p.generation++
	for _, item := range p.idle {
		item.conn.Close()
	}
	clear(p.idle)
	p.idle = p.idle[:0]
}

func (p *pool) fresh(ctx context.Context) (idleConn, error) {
	for ctx.Err() == nil {
		p.mu.Lock()
		if p.closed || p.server == nil {
			p.mu.Unlock()
			return idleConn{}, errors.New("configured upstream is unavailable")
		}
		server, generation := *p.server, p.generation
		p.mu.Unlock()
		conn, err := p.dial(ctx, server)
		if err != nil {
			return idleConn{}, err
		}
		p.mu.Lock()
		valid := !p.closed && p.server != nil && generation == p.generation && ctx.Err() == nil
		p.mu.Unlock()
		if valid {
			return idleConn{conn, time.Now(), generation}, nil
		}
		conn.Close() // 认证期间配置已变化：不能把旧凭据的连接放回新池。
	}
	return idleConn{}, ctx.Err()
}

func waitContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (p *pool) fill() {
	for p.ctx.Err() == nil {
		p.mu.Lock()
		p.expireLocked(time.Now())
		reserved := !p.closed && p.server != nil && len(p.idle)+p.pending < p.options.size
		if reserved {
			p.pending++ // 预留槽位，多个补池任务不会重复创建超额备用连接。
		}
		p.mu.Unlock()
		if !reserved {
			if !waitContext(p.ctx, p.options.checkInterval) {
				return
			}
			continue
		}
		item, err := p.fresh(p.ctx)
		p.mu.Lock()
		p.pending--
		if err == nil {
			if !p.closed && item.generation == p.generation && len(p.idle) < p.options.size {
				p.idle = append(p.idle, item)
				p.prepared.Add(1)
			} else {
				item.conn.Close()
			}
		}
		p.mu.Unlock()
		if err != nil {
			if p.ctx.Err() != nil {
				return
			}
			p.errors.Add(1)
			if !waitContext(p.ctx, p.options.retryDelay) {
				return
			}
		}
	}
}

func (p *pool) take(ctx context.Context) (net.Conn, error) {
	p.mu.Lock()
	p.expireLocked(time.Now())
	if p.closed || p.server == nil {
		p.mu.Unlock()
		return nil, errors.New("configured upstream is unavailable")
	}
	if len(p.idle) > 0 {
		item := p.idle[0]
		copy(p.idle, p.idle[1:])
		p.idle[len(p.idle)-1] = idleConn{}
		p.idle = p.idle[:len(p.idle)-1]
		p.mu.Unlock()
		p.served.Add(1)
		return item.conn, nil
	}
	p.mu.Unlock()
	p.misses.Add(1)
	item, err := p.fresh(ctx)
	if err != nil {
		return nil, err
	}
	p.served.Add(1)
	return item.conn, nil
}

func (p *pool) connect(address []byte) (net.Conn, error) {
	var lastErr error
	for attempt := 0; attempt < ConnectAttempts; attempt++ {
		if p.ctx.Err() != nil {
			return nil, p.ctx.Err()
		}
		conn, err := p.take(p.ctx)
		if err == nil {
			err = connectDestination(p.ctx, conn, address)
			if err == nil {
				return conn, nil
			}
			conn.Close()
		}
		lastErr = err
		p.errors.Add(1)
	}
	return nil, lastErr
}

func (p *pool) serve(local net.Conn) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		local.Close()
		return
	}
	p.handlers[local] = nil
	p.requests.Add(1)
	p.mu.Unlock()
	go p.handle(local)
}

func (p *pool) handle(local net.Conn) {
	var remote net.Conn
	defer func() {
		local.Close()
		if remote != nil {
			remote.Close()
		}
		p.mu.Lock()
		delete(p.handlers, local)
		p.mu.Unlock()
		p.requests.Done()
	}()
	address, err := readRequest(local)
	if err != nil {
		var code socksError
		if errors.As(err, &code) {
			_ = sendReply(local, byte(code))
		}
		p.errors.Add(1)
		return
	}
	remote, err = p.connect(address)
	if err != nil {
		code := socksError(1)
		_ = errors.As(err, &code)
		_ = sendReply(local, byte(code))
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.handlers[local] = remote
	p.mu.Unlock()
	if sendReply(local, 0) != nil {
		p.errors.Add(1)
		return
	}
	if relay(local, remote, &p.upBytes, &p.downBytes) != nil && p.ctx.Err() == nil {
		p.errors.Add(1)
	}
}

func (p *pool) close() {
	p.cancel()
	p.mu.Lock()
	p.closed = true
	for _, item := range p.idle {
		item.conn.Close()
	}
	clear(p.idle)
	p.idle = p.idle[:0]
	for local, remote := range p.handlers {
		local.Close()
		if remote != nil {
			remote.Close()
		}
	}
	p.mu.Unlock()
	p.workers.Wait()
	p.requests.Wait()
}

type poolStats struct {
	Port      int    `json:"port"`
	Available bool   `json:"available"`
	Idle      int    `json:"idle"`
	Prepared  uint64 `json:"prepared"`
	Served    uint64 `json:"served"`
	Misses    uint64 `json:"misses"`
	Errors    uint64 `json:"errors"`
	Active    int    `json:"active"`
	UpBytes   uint64 `json:"up_bytes"`
	DownBytes uint64 `json:"down_bytes"`
}

func (p *pool) stats(port int) poolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return poolStats{port, !p.closed && p.server != nil, len(p.idle), p.prepared.Load(),
		p.served.Load(), p.misses.Load(), p.errors.Load(), len(p.handlers), p.upBytes.Load(), p.downBytes.Load()}
}
