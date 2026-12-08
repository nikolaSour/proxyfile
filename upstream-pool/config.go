package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
)

type mappingEntry struct {
	Tag  string `json:"tag"`
	Port int    `json:"port"`
}

type upstream struct {
	Address  string
	Port     int
	User     string
	Password string
}

func (u upstream) endpoint() string {
	return net.JoinHostPort(u.Address, strconv.Itoa(u.Port))
}

// 不把 JSON 解析错误原文写入日志，避免无效的端口或其他字段携带凭据。
func readStableJSON(path string, out any) (os.FileInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open configuration file")
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() > MaxConfigBytes {
		return nil, errors.New("configuration must be a regular file within the size limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxConfigBytes+1))
	if err != nil || len(data) > MaxConfigBytes {
		return nil, errors.New("cannot read configuration within the size limit")
	}
	after, err := file.Stat()
	if err != nil || !sameStamp(before, after) {
		return nil, errors.New("configuration changed while reading")
	}
	current, err := os.Stat(path)
	if err != nil || !sameStamp(after, current) {
		return nil, errors.New("configuration was replaced while reading")
	}
	if json.Unmarshal(data, out) != nil {
		return nil, errors.New("configuration is not valid JSON for the expected schema")
	}
	return current, nil
}

func sameStamp(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func readMapping(path string) ([]mappingEntry, error) {
	var entries []mappingEntry
	if _, err := readStableJSON(path, &entries); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("mapping must contain at least one outbound")
	}
	tags, ports := make(map[string]bool), make(map[int]bool)
	for _, entry := range entries {
		if strings.TrimSpace(entry.Tag) == "" || entry.Port < 1024 || entry.Port > 65535 {
			return nil, errors.New("mapping requires a nonempty tag and an integer port from 1024 to 65535")
		}
		if tags[entry.Tag] || ports[entry.Port] {
			return nil, errors.New("mapping contains duplicate tags or ports")
		}
		tags[entry.Tag], ports[entry.Port] = true, true
	}
	return entries, nil
}

func parseUpstream(raw json.RawMessage) *upstream {
	var settings struct {
		Address string          `json:"address"`
		Port    json.RawMessage `json:"port"`
		User    string          `json:"user"`
		Pass    string          `json:"pass"`
		Servers json.RawMessage `json:"servers"`
	}
	if json.Unmarshal(raw, &settings) != nil {
		return nil
	}
	if settings.Servers != nil {
		var servers []struct {
			Address string          `json:"address"`
			Port    json.RawMessage `json:"port"`
			Users   []struct {
				User string `json:"user"`
				Pass string `json:"pass"`
			} `json:"users"`
		}
		if json.Unmarshal(settings.Servers, &servers) != nil || len(servers) != 1 || len(servers[0].Users) != 1 {
			return nil
		}
		server := servers[0]
		settings.Address, settings.Port = server.Address, server.Port
		settings.User, settings.Pass = server.Users[0].User, server.Users[0].Pass
	}
	var port int
	if json.Unmarshal(settings.Port, &port) != nil {
		var text string
		if json.Unmarshal(settings.Port, &text) != nil || text == "" {
			return nil
		}
		for _, digit := range text {
			if digit < '0' || digit > '9' {
				return nil
			}
		}
		var err error
		port, err = strconv.Atoi(text)
		if err != nil {
			return nil
		}
	}
	if settings.Address == "" || strings.TrimSpace(settings.Address) != settings.Address || port < 1 || port > 65535 {
		return nil
	}
	if len(settings.User) < 1 || len(settings.User) > 255 || len(settings.Pass) < 1 || len(settings.Pass) > 255 {
		return nil
	}
	return &upstream{settings.Address, port, settings.User, settings.Pass}
}

func readUpstreams(path string, entries []mappingEntry) (map[string]*upstream, os.FileInfo, error) {
	var config struct {
		Outbounds []*struct {
			Tag      string          `json:"tag"`
			Protocol string          `json:"protocol"`
			Settings json.RawMessage `json:"settings"`
		} `json:"outbounds"`
	}
	stamp, err := readStableJSON(path, &config)
	if err != nil {
		return nil, nil, err
	}
	if config.Outbounds == nil {
		return nil, nil, errors.New("Xray configuration requires an outbounds array")
	}
	servers, seen := make(map[string]*upstream), make(map[string]bool)
	for _, entry := range entries {
		servers[entry.Tag] = nil
	}
	for _, outbound := range config.Outbounds {
		if outbound == nil {
			return nil, nil, errors.New("Xray outbounds must contain objects")
		}
		if _, wanted := servers[outbound.Tag]; !wanted {
			continue
		}
		if seen[outbound.Tag] {
			servers[outbound.Tag] = nil
			continue
		}
		seen[outbound.Tag] = true
		if outbound.Protocol == "socks" {
			servers[outbound.Tag] = parseUpstream(outbound.Settings)
		}
	}
	return servers, stamp, nil
}

func loadInitial(configPath, mappingPath string) ([]mappingEntry, map[string]*upstream, os.FileInfo, error) {
	entries, err := readMapping(mappingPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("mapping: %w", err)
	}
	servers, stamp, err := readUpstreams(configPath, entries)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("Xray: %w", err)
	}
	for _, entry := range entries {
		if servers[entry.Tag] == nil {
			return nil, nil, nil, errors.New("each mapped outbound must have exactly one authenticated SOCKS upstream and a unique tag")
		}
	}
	return entries, servers, stamp, nil
}
