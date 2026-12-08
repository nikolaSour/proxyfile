// upstream-pool 为 Xray 出站提供仅监听回环地址的 SOCKS5 预认证连接池。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// 关键参数集中在这里。修改连接数、缓冲或超时后重新编译即可；路径也可用命令行覆盖。
const (
	// DefaultConfigPath 是 3x-ui 生成的 Xray 运行配置；凭据只从该文件读取。
	DefaultConfigPath = "/usr/local/x-ui/bin/config.json"
	// DefaultMappingPath 保存出站 tag 和本地端口的对应关系，不保存密码。
	DefaultMappingPath = "/etc/upstream-pool/mapping.json"
	// ListenAddress 固定为回环地址，本地 SOCKS5 不要求认证，不能暴露到公网。
	ListenAddress = "127.0.0.1"
	// PoolSize 是每个出口的备用连接上限，不限制已经投入使用的业务连接。
	// 小内存服务器从 4 开始；突发请求多、且供应商允许时，可增加到 16。
	PoolSize = 4
	// PoolWorkers 是每个出口并发补池的任务数，通常不需要超过 PoolSize。
	PoolWorkers = 2
	// IdleMaxAge 从上游认证完成开始计算，过期后关闭，避免使用已失效的备用连接。
	IdleMaxAge = 8 * time.Second
	// HandshakeTimeout 分别限制本地握手、上游建连认证、上游 CONNECT 阶段。
	// 已建立的业务长连接不使用这个超时。
	HandshakeTimeout = 6 * time.Second
	// ConfigPollInterval 定期检查 Xray 配置；也可发送 SIGHUP 立即重新读取。
	ConfigPollInterval = 2 * time.Second
	// PoolCheckInterval 是备用连接过期检查及满池后再次尝试补池的间隔。
	PoolCheckInterval = 200 * time.Millisecond
	// RefillRetryDelay 是补池失败后的重试间隔，避免上游故障时反复忙循环。
	RefillRetryDelay = time.Second
	// ConnectAttempts 包含第一次尝试；失败后只重试同一出口，绝不回退到直连。
	ConnectAttempts = 2
	// RelayBufferSize 是每个转发方向的缓冲；一个业务连接使用两个，共 32 KiB。
	// 包括空闲中的业务连接；不包括内核 TCP 缓冲及其他 Go 对象。
	RelayBufferSize = 16 * 1024
	// BufferCacheSlots 限制可复用的空闲缓冲数量，避免流量高峰后缓存无限保留。
	// 当前上限为 32 × 16 KiB = 512 KiB；设为 0 可以关闭空闲缓冲缓存。
	BufferCacheSlots = 32
	// MaxConfigBytes 限制单次配置读取大小，避免误读超大文件造成内存突增。
	MaxConfigBytes = 16 * 1024 * 1024
)

func main() {
	config := flag.String("config", DefaultConfigPath, "Xray runtime config.json path")
	mapping := flag.String("mapping", DefaultMappingPath, "outbound tag / loopback port mapping path")
	check := flag.Bool("check", false, "validate configuration without opening sockets")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	logger := log.New(os.Stdout, "", log.LstdFlags|log.LUTC)
	if *check {
		entries, _, _, err := loadInitial(*config, *mapping)
		if err != nil {
			logger.Printf("configuration check failed: %v", err)
			os.Exit(1)
		}
		fmt.Printf("OK: %d authenticated upstreams; loopback TCP only\n", len(entries))
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1, syscall.SIGHUP)
	defer signal.Stop(signals)
	if err := runService(ctx, *config, *mapping, signals, logger); err != nil {
		logger.Printf("pool service failed: %v", err)
		os.Exit(1)
	}
}
