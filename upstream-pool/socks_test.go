package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 测试服务器追踪真实 TCP 连接，测试结束时关闭并等待全部 goroutine。
func startTCPServer(t *testing.T, handle func(net.Conn)) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var workers sync.WaitGroup
	connections := make(map[net.Conn]bool)
	closing := false
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closing {
				mu.Unlock()
				conn.Close()
				return
			}
			connections[conn] = true
			workers.Add(1)
			mu.Unlock()
			go func() {
				defer workers.Done()
				defer func() {
					conn.Close()
					mu.Lock()
					delete(connections, conn)
					mu.Unlock()
				}()
				handle(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		closing = true
		for conn := range connections {
			conn.Close()
		}
		mu.Unlock()
		workers.Wait()
	})
	return listener
}

type fakeProxy struct {
	authenticated atomic.Int64
	connected     atomic.Int64
	rejectNext    atomic.Bool
	addresses     chan []byte
	server        upstream
}

func newFakeProxy(t *testing.T) *fakeProxy {
	t.Helper()
	proxy := &fakeProxy{addresses: make(chan []byte, 128)}
	listener := startTCPServer(t, func(conn net.Conn) {
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		var hello [3]byte
		if _, err := io.ReadFull(conn, hello[:]); err != nil || hello != [3]byte{5, 1, 2} {
			return
		}
		for _, part := range [][]byte{{5}, {2}} {
			if writeAll(conn, part) != nil {
				return
			}
		}
		var auth [2]byte
		if _, err := io.ReadFull(conn, auth[:]); err != nil || auth[0] != 1 {
			return
		}
		user := make([]byte, int(auth[1]))
		if _, err := io.ReadFull(conn, user); err != nil {
			return
		}
		var size [1]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return
		}
		password := make([]byte, int(size[0]))
		if _, err := io.ReadFull(conn, password); err != nil {
			return
		}
		if string(user) != "test-user" || string(password) != "test-password" {
			_ = writeAll(conn, []byte{1, 1})
			return
		}
		if writeAll(conn, []byte{1, 0}) != nil {
			return
		}
		proxy.authenticated.Add(1)
		var command [4]byte
		if _, err := io.ReadFull(conn, command[:]); err != nil || command[0] != 5 || command[1] != 1 {
			return
		}
		address, err := readAddress(conn, command[3])
		if err != nil {
			return
		}
		proxy.connected.Add(1)
		proxy.addresses <- address
		if proxy.rejectNext.CompareAndSwap(true, false) {
			_ = sendReply(conn, 4)
			return
		}
		for _, part := range [][]byte{{5, 0}, {0, 1, 0}, {0, 0, 0, 0, 0}} {
			if writeAll(conn, part) != nil {
				return
			}
		}
		payload, err := io.ReadAll(conn)
		if err != nil {
			return
		}
		digest := sha256.Sum256(payload)
		if writeAll(conn, digest[:]) != nil || writeAll(conn, payload) != nil {
			return
		}
		_ = conn.(*net.TCPConn).CloseWrite()
	})
	host, portText, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(portText)
	proxy.server = upstream{host, port, "test-user", "test-password"}
	return proxy
}

func startPoolServer(t *testing.T, p *pool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			p.serve(conn)
		}
	}()
	t.Cleanup(func() { listener.Close(); <-done; p.close() })
	return listener.Addr().String()
}

func requestThroughPool(endpoint string, address, payload []byte) error {
	conn, err := net.DialTimeout("tcp", endpoint, time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeAll(conn, []byte{5, 2, 2, 0}); err != nil {
		return err
	}
	var greeting [2]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting != [2]byte{5, 0} {
		return errors.New("local no-auth negotiation failed")
	}
	if err := writeAll(conn, append([]byte{5, 1, 0}, address...)); err != nil {
		return err
	}
	var reply [10]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil || reply[1] != 0 {
		return errors.New("local CONNECT failed")
	}
	if err := writeAll(conn, payload); err != nil {
		return err
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		return err
	}
	response, err := io.ReadAll(conn)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(payload)
	expected := append(digest[:], payload...)
	if !bytes.Equal(response, expected) {
		return fmt.Errorf("response mismatch: got %d bytes, want %d", len(response), len(expected))
	}
	return nil
}

func TestSOCKSPoolConcurrentHalfCloseAndCleanup(t *testing.T) {
	proxy := newFakeProxy(t)
	p := newPool(context.Background(), &proxy.server, testPoolOptions())
	p.start()
	endpoint := startPoolServer(t, p)
	eventually(t, func() bool { return p.stats(0).Idle == 4 })
	if proxy.connected.Load() != 0 {
		t.Fatal("preauthentication must not send CONNECT before a real request")
	}
	address := append([]byte{3, 12}, []byte("echo.invalid")...)
	address = append(address, 0, 80)
	const concurrency = 32
	results := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		go func(i int) {
			results <- requestThroughPool(endpoint, address, bytes.Repeat([]byte{byte(i)}, 65536+i))
		}(i)
	}
	for i := 0; i < concurrency; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, func() bool { return p.stats(0).Active == 0 })
	if proxy.connected.Load() != concurrency {
		t.Fatal("unexpected number of destination connections")
	}
	wantUp := uint64(concurrency*65536 + concurrency*(concurrency-1)/2)
	if p.upBytes.Load() != wantUp || p.downBytes.Load() != wantUp+concurrency*sha256.Size {
		t.Fatal("byte counters did not include all forwarded payloads")
	}
	for i := 0; i < concurrency; i++ {
		if got := <-proxy.addresses; !bytes.Equal(got, address) {
			t.Fatal("domain address must reach upstream unchanged")
		}
	}
	if p.stats(0).Idle > p.options.size {
		t.Fatal("refill exceeded standby capacity")
	}
}

func TestSOCKSRetryAndAuthenticationRejection(t *testing.T) {
	proxy := newFakeProxy(t)
	p := newPool(context.Background(), &proxy.server, testPoolOptions())
	endpoint := startPoolServer(t, p) // 不启动补池，确定性覆盖空池现场认证。
	address := []byte{1, 127, 0, 0, 1, 0, 80}
	proxy.rejectNext.Store(true)
	if err := requestThroughPool(endpoint, address, []byte("reply after upload EOF")); err != nil {
		t.Fatal(err)
	}
	if proxy.connected.Load() != 2 || p.misses.Load() != 2 {
		t.Fatal("failed CONNECT must retry on the same upstream")
	}
	bad := proxy.server
	bad.Password = "wrong"
	p.update(&bad)
	if err := requestThroughPool(endpoint, address, []byte("must not be forwarded")); err == nil {
		t.Fatal("invalid authentication must fail")
	}
	if proxy.connected.Load() != 2 {
		t.Fatal("invalid credentials reached destination CONNECT")
	}
	p.update(&proxy.server)
	if err := requestThroughPool(endpoint, address, []byte("recovered")); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return p.stats(0).Active == 0 })
}

func TestAddressTypesAndUnsupportedLocalMethods(t *testing.T) {
	for _, address := range [][]byte{
		{1, 127, 0, 0, 1, 0, 80},
		append([]byte{4}, make([]byte, 18)...),
		{3, 1, 'x', 0, 80},
	} {
		got, err := readAddress(bytes.NewReader(address[1:]), address[0])
		if err != nil || !bytes.Equal(got, address) {
			t.Fatal("address bytes were not preserved")
		}
	}
	if _, err := readAddress(bytes.NewReader([]byte{0}), 3); err == nil {
		t.Fatal("zero-length domain must be rejected")
	}
	for _, command := range []byte{2, 3} {
		local, client := net.Pipe()
		result := make(chan error, 1)
		go func() { _, err := readRequest(local); local.Close(); result <- err }()
		client.SetDeadline(time.Now().Add(time.Second))
		_ = writeAll(client, []byte{5, 1, 0})
		_, _ = io.ReadFull(client, make([]byte, 2))
		_ = writeAll(client, []byte{5, command, 0, 1})
		var rejected socksError
		if err := <-result; !errors.As(err, &rejected) || rejected != 7 {
			t.Fatal("BIND/UDP ASSOCIATE must be rejected")
		}
		client.Close()
	}
	local, client := net.Pipe()
	result := make(chan error, 1)
	go func() { _, err := readRequest(local); local.Close(); result <- err }()
	client.SetDeadline(time.Now().Add(time.Second))
	_ = writeAll(client, []byte{5, 1, 2})
	var reply [2]byte
	_, _ = io.ReadFull(client, reply[:])
	if reply != [2]byte{5, 255} || <-result == nil {
		t.Fatal("local authenticated-only methods must be rejected")
	}
	client.Close()
}
