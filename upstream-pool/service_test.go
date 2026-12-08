package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(data)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	return port
}

func serviceFixtures(t *testing.T, server upstream, entries []mappingEntry) (string, string) {
	t.Helper()
	dir := t.TempDir()
	configPath, mappingPath := filepath.Join(dir, "config.json"), filepath.Join(dir, "mapping.json")
	outbounds := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		outbounds = append(outbounds, map[string]any{"tag": entry.Tag, "protocol": "socks",
			"settings": map[string]any{"address": server.Address, "port": server.Port, "user": server.User, "pass": server.Password}})
	}
	config, _ := json.Marshal(map[string]any{"outbounds": outbounds})
	mapping, _ := json.Marshal(entries)
	writeFixture(t, configPath, string(config))
	writeFixture(t, mappingPath, string(mapping))
	return configPath, mappingPath
}

func TestServiceSignalsAndShutdown(t *testing.T) {
	proxy := newFakeProxy(t)
	port := freePort(t)
	config, mapping := serviceFixtures(t, proxy.server, []mappingEntry{{"example-outbound", port}})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	signals := make(chan os.Signal, 4)
	logs := &lockedLog{}
	done := make(chan error, 1)
	go func() { done <- runService(ctx, config, mapping, signals, log.New(logs, "", 0)) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("service did not shut down")
		}
	})
	eventually(t, func() bool { return strings.Contains(logs.String(), "READY") })
	endpoint := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	address := []byte{1, 127, 0, 0, 1, 0, 80}
	if err := requestThroughPool(endpoint, address, []byte("service path")); err != nil {
		t.Fatal(err)
	}
	signals <- syscall.SIGUSR1
	eventually(t, func() bool { return strings.Contains(logs.String(), `"event":"pool_stats"`) })
	if strings.Contains(logs.String(), proxy.server.Password) || strings.Contains(logs.String(), proxy.server.User) {
		t.Fatal("service logs leaked credentials")
	}
	writeFixture(t, config, `{"outbounds":[]}`)
	signals <- syscall.SIGHUP
	eventually(t, func() bool { return strings.Contains(logs.String(), "configuration reloaded") })
	if err := requestThroughPool(endpoint, address, nil); err == nil {
		t.Fatal("SIGHUP did not disable the removed upstream")
	}
	// 不完成握手的客户端也必须在服务取消时被关闭。
	conn, err := net.DialTimeout("tcp", endpoint, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	_ = writeAll(conn, []byte{5, 1, 0})
	if _, err := io.ReadFull(conn, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("shutdown did not close the local connection: %v", err)
	}
}

func TestServiceRollsBackListenersOnStartupFailure(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	first := freePort(t)
	second := occupied.Addr().(*net.TCPAddr).Port
	server := upstream{"egress.example.invalid", 443, "u", "p"}
	config, mapping := serviceFixtures(t, server, []mappingEntry{{"a", first}, {"b", second}})
	if err := runService(context.Background(), config, mapping, nil, log.New(io.Discard, "", 0)); err == nil {
		t.Fatal("occupied port must abort startup")
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(first)))
	if err != nil {
		t.Fatal("startup failure left an earlier listener open")
	}
	listener.Close()
}
