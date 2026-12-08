package main

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not become true before timeout")
		}
		time.Sleep(time.Millisecond)
	}
}

func testPoolOptions() poolOptions {
	return poolOptions{size: 4, workers: 2, maxAge: time.Minute,
		checkInterval: time.Millisecond, retryDelay: time.Millisecond}
}

func TestEmptyPoolAuthenticatesImmediatelyAndExpiresIdle(t *testing.T) {
	server := &upstream{Address: "mock.invalid", Port: 443, User: "u", Password: "p"}
	p := newPool(context.Background(), server, testPoolOptions())
	defer p.close()
	var calls atomic.Int64
	p.dial = func(ctx context.Context, got upstream) (net.Conn, error) {
		if got != *server {
			return nil, errors.New("wrong upstream")
		}
		calls.Add(1)
		conn, peer := net.Pipe()
		peer.Close()
		return conn, nil
	}
	old, oldPeer := net.Pipe()
	defer oldPeer.Close()
	p.idle = append(p.idle, idleConn{old, time.Now().Add(-time.Hour), p.generation})
	conn, err := p.take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if calls.Load() != 1 || p.misses.Load() != 1 || p.served.Load() != 1 {
		t.Fatal("empty/expired pool should authenticate exactly one new connection")
	}
	if _, err := oldPeer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("expired socket must be closed")
	}
}

func TestCredentialChangeDiscardsInflightAuthentication(t *testing.T) {
	old := &upstream{Address: "mock.invalid", Port: 443, User: "u", Password: "old"}
	p := newPool(context.Background(), old, testPoolOptions())
	defer p.close()
	started, release := make(chan struct{}), make(chan struct{})
	oldConn, oldPeer := net.Pipe()
	defer oldPeer.Close()
	var calls atomic.Int64
	p.dial = func(ctx context.Context, got upstream) (net.Conn, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
				return oldConn, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if got.Password != "new" {
			return nil, errors.New("did not use updated credentials")
		}
		conn, peer := net.Pipe()
		peer.Close()
		return conn, nil
	}
	result := make(chan error, 1)
	go func() {
		item, err := p.fresh(p.ctx)
		if err == nil {
			item.conn.Close()
		}
		result <- err
	}()
	<-started
	p.update(&upstream{Address: old.Address, Port: old.Port, User: old.User, Password: "new"})
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("in-flight authentication must retry with the new generation")
	}
	if _, err := oldPeer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("old authenticated socket must be discarded")
	}
}

func TestRefillReservationsBoundConcurrentPreparation(t *testing.T) {
	options := testPoolOptions()
	options.size, options.workers = 2, 8
	p := newPool(context.Background(), &upstream{Address: "mock.invalid"}, options)
	defer p.close()
	gate := make(chan struct{})
	var calls atomic.Int64
	p.dial = func(ctx context.Context, _ upstream) (net.Conn, error) {
		calls.Add(1)
		select {
		case <-gate:
			conn, peer := net.Pipe()
			peer.Close()
			return conn, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.start()
	eventually(t, func() bool { return calls.Load() >= 2 })
	close(gate)
	eventually(t, func() bool { return p.stats(0).Idle == 2 })
	if calls.Load() != 2 {
		t.Fatalf("prepared %d connections for only 2 slots", calls.Load())
	}
}

func TestShutdownCancelsBlockedRefillAndLocalHandshake(t *testing.T) {
	p := newPool(context.Background(), &upstream{Address: "mock.invalid"}, testPoolOptions())
	started := make(chan struct{}, 8)
	p.dial = func(ctx context.Context, _ upstream) (net.Conn, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	p.start()
	<-started
	conn, client := net.Pipe()
	defer client.Close()
	p.serve(conn) // 客户端不发送握手，关闭服务必须唤醒其阻塞读取。
	done := make(chan struct{})
	go func() { p.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not release blocked operations")
	}
	if stats := p.stats(0); stats.Active != 0 || stats.Idle != 0 || stats.Available {
		t.Fatal("shutdown retained active or standby connections")
	}
}
