package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"
)

type service struct {
	entries    []mappingEntry
	pools      map[string]*pool
	listeners  []net.Listener
	acceptors  sync.WaitGroup
	stamp      os.FileInfo
	reloadWarn bool
}

func (s *service) reload(path string, force bool, logger *log.Logger) {
	current, err := os.Stat(path)
	if !force && err == nil && sameStamp(s.stamp, current) {
		return
	}
	servers, stamp, err := readUpstreams(path, s.entries)
	if err != nil {
		if !s.reloadWarn {
			logger.Print("configuration reload failed; retaining last valid configuration")
			s.reloadWarn = true
		}
		return
	}
	for tag, server := range servers {
		s.pools[tag].update(server)
	}
	s.stamp, s.reloadWarn = stamp, false
	logger.Print("upstream configuration reloaded")
}

func (s *service) printStats(logger *log.Logger) {
	entries := make([]poolStats, 0, len(s.entries))
	for _, entry := range s.entries {
		entries = append(entries, s.pools[entry.Tag].stats(entry.Port))
	}
	data, _ := json.Marshal(struct {
		Event string      `json:"event"`
		Pools []poolStats `json:"pools"`
	}{"pool_stats", entries})
	// 单独输出纯 JSON，便于沿用现有 journalctl 统计工具。
	logger.Writer().Write(append(data, '\n'))
}

func (s *service) close() {
	for _, listener := range s.listeners {
		listener.Close()
	}
	s.acceptors.Wait()
	for _, p := range s.pools {
		p.close()
	}
}

func runService(parent context.Context, configPath, mappingPath string, signals <-chan os.Signal, logger *log.Logger) error {
	entries, servers, stamp, err := loadInitial(configPath, mappingPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	s := &service{entries: entries, pools: make(map[string]*pool), stamp: stamp}
	defer s.close()
	for _, entry := range entries {
		s.pools[entry.Tag] = newPool(ctx, servers[entry.Tag], defaultPoolOptions())
		listener, err := net.Listen("tcp", net.JoinHostPort(ListenAddress, strconv.Itoa(entry.Port)))
		if err != nil {
			return fmt.Errorf("cannot listen on loopback port %d", entry.Port)
		}
		s.listeners = append(s.listeners, listener)
	}
	failures := make(chan error, len(entries))
	for i, entry := range entries {
		p, listener, port := s.pools[entry.Tag], s.listeners[i], entry.Port
		p.start()
		s.acceptors.Add(1)
		go func() {
			defer s.acceptors.Done()
			for {
				conn, err := listener.Accept()
				if err != nil {
					if ctx.Err() == nil {
						failures <- fmt.Errorf("loopback listener on port %d failed", port)
					}
					return
				}
				p.serve(conn)
			}
		}()
	}
	logger.Printf("READY %d authenticated SOCKS pools on %s; TCP CONNECT only", len(entries), ListenAddress)
	ticker := time.NewTicker(ConfigPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-failures:
			cancel()
			return err
		case <-ticker.C:
			s.reload(configPath, false, logger)
		case sig := <-signals:
			switch sig {
			case syscall.SIGUSR1:
				s.printStats(logger)
			case syscall.SIGHUP:
				s.reload(configPath, true, logger)
			}
		}
	}
}
