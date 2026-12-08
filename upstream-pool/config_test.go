package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestParseUpstream(t *testing.T) {
	for _, test := range []struct {
		name, settings string
		valid          bool
	}{
		{"nested", `{"servers":[{"address":"egress.example.invalid","port":443,"users":[{"user":"u","pass":"p"}]}]}`, true},
		{"flat IPv6", `{"address":"::1","port":"443","user":"u","pass":"p"}`, true},
		{"empty servers", `{"servers":[],"address":"host","port":443,"user":"u","pass":"p"}`, false},
		{"multiple users", `{"servers":[{"address":"host","port":443,"users":[{"user":"u","pass":"p"},{"user":"v","pass":"q"}]}]}`, false},
		{"no auth", `{"address":"host","port":443}`, false},
		{"port overflow", `{"address":"host","port":"99999999999999999999999","user":"u","pass":"p"}`, false},
		{"float port", `{"address":"host","port":443.5,"user":"u","pass":"p"}`, false},
		{"signed port", `{"address":"host","port":"+443","user":"u","pass":"p"}`, false},
		{"empty address", `{"address":"","port":443,"user":"u","pass":"p"}`, false},
		{"whitespace address", `{"address":" host","port":443,"user":"u","pass":"p"}`, false},
		{"UTF8 credential bytes", `{"address":"host","port":443,"user":"` + strings.Repeat("中", 86) + `","pass":"p"}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := parseUpstream(json.RawMessage(test.settings))
			if (got != nil) != test.valid {
				t.Fatalf("valid = %v, want %v", got != nil, test.valid)
			}
			if got != nil && (got.Port != 443 || got.User != "u" || got.Password != "p") {
				t.Fatal("normalization changed the upstream fields")
			}
		})
	}
}

func TestMappingValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mapping.json")
	for _, body := range []string{
		`[]`, `null`, `[{"tag":"","port":32400}]`,
		`[{"tag":"a","port":1023}]`, `[{"tag":"a","port":65536}]`,
		`[{"tag":"a","port":"32400"}]`,
		`[{"tag":"a","port":32400},{"tag":"a","port":32401}]`,
		`[{"tag":"a","port":32400},{"tag":"b","port":32400}]`,
	} {
		writeFixture(t, path, body)
		if _, err := readMapping(path); err == nil {
			t.Fatalf("accepted invalid mapping: %s", body)
		}
	}
	writeFixture(t, path, `[{"tag":"a","port":32400,"pool_tag":"old-pool-tag"}]`)
	if entries, err := readMapping(path); err != nil || len(entries) != 1 {
		t.Fatal("existing mapping with additional fields must remain compatible")
	}
}

func TestReadUpstreamsFailClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	entries := []mappingEntry{{"a", 32400}, {"b", 32401}}
	outbound := `{"tag":"a","protocol":"socks","settings":{"address":"host","port":443,"user":"u","pass":"p"}}`
	writeFixture(t, path, `{"outbounds":[`+outbound+`]}`)
	servers, _, err := readUpstreams(path, entries)
	if err != nil || servers["a"] == nil || servers["b"] != nil {
		t.Fatal("missing outbound should disable only the affected pool")
	}
	writeFixture(t, path, `{"outbounds":[`+outbound+`,`+outbound+`,`+outbound+`]}`)
	servers, _, err = readUpstreams(path, entries)
	if err != nil || servers["a"] != nil {
		t.Fatal("duplicate tags must disable their pool")
	}
	for _, body := range []string{`{`, `{}`, `{"outbounds":null}`, `{"outbounds":{}}`, `{"outbounds":[null]}`} {
		writeFixture(t, path, body)
		if _, _, err := readUpstreams(path, entries); err == nil {
			t.Fatal("structurally invalid configuration must be retried")
		}
	}
}

func TestReloadKeepsActiveConnectionsAndRejectsMalformedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	const valid = `{"outbounds":[{"tag":"a","protocol":"socks","settings":{"address":"host","port":443,"user":"u","pass":"p"}}]}`
	writeFixture(t, path, valid)
	entries := []mappingEntry{{"a", 32400}}
	servers, stamp, err := readUpstreams(path, entries)
	if err != nil {
		t.Fatal(err)
	}
	p := newPool(context.Background(), servers["a"], defaultPoolOptions())
	defer p.close()
	idle, idlePeer := net.Pipe()
	defer idlePeer.Close()
	active, activePeer := net.Pipe()
	defer activePeer.Close()
	p.idle = append(p.idle, idleConn{conn: idle})
	p.handlers[active] = nil
	s := service{entries: entries, pools: map[string]*pool{"a": p}, stamp: stamp}
	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)
	writeFixture(t, path, `{"outbounds":[{"secret":"never-log-this-password"`)
	s.reload(path, true, logger)
	if p.server == nil || len(p.idle) != 1 || strings.Contains(logs.String(), "never-log-this-password") {
		t.Fatal("malformed file must retain current upstream without logging its content")
	}
	writeFixture(t, path, strings.Replace(valid, `"pass":"p"`, `"pass":"new"`, 1))
	s.reload(path, true, logger)
	if p.server.Password != "new" || len(p.idle) != 0 || len(p.handlers) != 1 {
		t.Fatal("credential reload must clear standby connections and preserve active ones")
	}
	if _, err := idlePeer.Write([]byte{1}); err == nil {
		t.Fatal("old standby connection was not closed")
	}
	writeFixture(t, path, `{"outbounds":[]}`)
	s.reload(path, true, logger)
	if p.server != nil || p.stats(32400).Available {
		t.Fatal("removed upstream must disable new connections")
	}
	if _, err := p.take(context.Background()); err == nil {
		t.Fatal("removed upstream must never fall back to direct access")
	}
}

func TestReplacementChangesConfigStamp(t *testing.T) {
	dir := t.TempDir()
	path, replacement := filepath.Join(dir, "config.json"), filepath.Join(dir, "next.json")
	writeFixture(t, path, `{}`)
	before, _ := os.Stat(path)
	writeFixture(t, replacement, `{}`)
	if err := os.Chtimes(replacement, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	if sameStamp(before, after) {
		t.Fatal("atomic replacement with the same size and timestamp must be detected")
	}
}
