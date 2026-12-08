# Go 上游 SOCKS5 预认证连接池

提前完成住宅 SOCKS5 上游的 TCP 建连及用户名密码认证，把尚未发送 CONNECT 的连接暂存起来。Xray 请求到来时，取一条连接再发送当次目标地址，减少等待握手的时间。TLS 与应用数据原样转发。

只使用 Go 标准库。编译时关闭 CGO 后，Linux 服务器不需要安装 Go、Python 或额外的 C 运行库。

```text
客户端 → Xray → 127.0.0.1:32400 → 指定 SOCKS5 上游 → 目标网站
```

## 参数

关键常数集中在 [main.go](main.go) 文件顶部，并有中文注释。修改后重新编译。

| 常数 | 默认值 | 含义 |
| --- | --- | --- |
| `DefaultConfigPath` | `/usr/local/x-ui/bin/config.json` | Xray 运行配置，读取上游地址与凭据 |
| `DefaultMappingPath` | `/etc/upstream-pool/mapping.json` | 出站 tag 和本地监听端口的映射 |
| `ListenAddress` | `127.0.0.1` | 本地监听地址；本地 SOCKS5 无需认证 |
| `PoolSize` | `4` | 每出口最多保留的备用连接数 |
| `PoolWorkers` | `2` | 每出口并发补池任务数 |
| `IdleMaxAge` | `8s` | 从认证完成开始计算的备用连接寿命 |
| `HandshakeTimeout` | `6s` | 各握手阶段的超时，业务连接建立后清除 |
| `ConfigPollInterval` | `2s` | Xray 配置检查间隔 |
| `PoolCheckInterval` | `200ms` | 过期检查与补池检查间隔 |
| `RefillRetryDelay` | `1s` | 后台补池失败后的等待时间 |
| `ConnectAttempts` | `2` | 包含第一次连接在内的 CONNECT 尝试次数 |
| `RelayBufferSize` | `16 KiB` | 每个方向的用户态转发缓冲 |
| `BufferCacheSlots` | `32` | 空闲转发缓冲缓存上限，总计最多 512 KiB |
| `MaxConfigBytes` | `16 MiB` | 单个配置文件的读取上限 |

`PoolSize` 限制备用连接，活跃业务连接不受此数值限制。每条活跃连接有两个转发缓冲，共 32 KiB；400 条连接仅这些缓冲就约为 12.5 MiB，此外还有 Go 运行时、连接对象和内核 TCP 缓冲。这里没有宣称未经实测的整体内存降幅。

## 编译和测试

在装有 Go 1.23 或更新版本的开发机执行，以下命令从本目录运行。Mac 可以直接交叉编译 Linux 文件：

```sh
go test -race ./...
go vet ./...
mkdir -p dist
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o dist/upstream-pool-linux-amd64 .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' -o dist/upstream-pool-linux-arm64 .
```

`amd64` 对应常见 Intel/AMD VPS，`arm64` 对应 ARM 服务器。生成的文件不提交到 Git。测试使用本机回环 TCP 端口与模拟 SOCKS5 上游，不访问真实代理或外网。

## 配置与安装

在面板中保留原有 SOCKS5 出站及账号。把 [mapping.example.json](mapping.example.json) 中的 `tag` 改为原始上游出站的实际 tag，端口选未被占用的回环端口。映射兼容原 Python 服务的 `[{"tag":"…","port":32400}]` 格式，额外字段会忽略。

支持 Xray 的两种 SOCKS5 配置形态：

```json
{"protocol":"socks","tag":"relay-us","settings":{"servers":[{"address":"egress.example.invalid","port":443,"users":[{"user":"你的账号","pass":"你的密码"}]}]}}
```

```json
{"protocol":"socks","tag":"relay-us","settings":{"address":"egress.example.invalid","port":443,"user":"你的账号","pass":"你的密码"}}
```

一个映射出站只能有一个上游和一组认证信息。密码按 UTF-8 字节计，用户名、密码均为 1～255 字节。配置中的端口可为整数或仅包含 ASCII 数字的字符串。

把对应架构的二进制、映射和 [upstream-pool.service](upstream-pool.service) 传到服务器，再执行：

```sh
sudo install -m 0755 upstream-pool-linux-amd64 /usr/local/bin/upstream-pool
sudo install -d -m 0700 /etc/upstream-pool
sudo install -m 0600 mapping.json /etc/upstream-pool/mapping.json
sudo install -m 0644 upstream-pool.service /etc/systemd/system/upstream-pool.service

# 只检查配置，不监听端口、不连接上游。
sudo /usr/local/bin/upstream-pool -check
sudo systemctl daemon-reload
sudo systemctl enable --now upstream-pool
sudo journalctl -u upstream-pool -n 20 --no-pager
```

ARM 服务器替换上面的二进制名称。如果 Xray 配置或映射位置不同，在 service 的 `ExecStart` 中修改 `-config`、`-mapping`。

若替换已部署的 Python 池，先保留其脚本和服务配置，核对映射、参数及端口。完成 Go 配置检查后停止原池，再启动 Go 服务；两个服务不能同时监听同一端口。默认备用容量是 `4/2`，若原服务是 `16/4`，需要在切换前决定是否保持原容量。回滚时停止 Go 服务、启动原服务即可。

## 接入 Xray / 3x-ui

在面板新增一个 SOCKS5 出站，例如 tag 为 `relay-us-pool`，服务器地址 `127.0.0.1`，端口 `32400`，本地无需账号。为指定入站增加 `network=tcp` 的路由，指向这个新出站，并放在原始上游通用路由前。原始上游出站继续保存凭据，映射必须引用原始出站的 tag。

池仅支持 TCP CONNECT。目标 IPv4、IPv6 或域名字节会原样发给上游，域名由上游解析。UDP ASSOCIATE 与 BIND 会被拒绝；DNS UDP 和其他 UDP 继续走原有路线。

空池时立即新建并认证同一个上游，CONNECT 失败最多尝试两次，不切换出口，也不回退到服务器直连。已连接到具体网站的 socket 使用完毕后关闭，不放回备用池。远端提前关闭备用连接时，会在 CONNECT 阶段发现并按相同规则重试。

## 更新、统计与退出

- 地址、端口或凭据改变：关闭旧备用连接，认证中的旧连接通过版本号检查后丢弃；已进入业务转发的连接继续运行。
- 映射的上游消失、类型变为非 SOCKS、字段失效或 tag 重复：关闭该池备用连接，新请求失败，其他池不受影响。
- Xray 文件读取失败、JSON 不完整或读取期间被替换：保留上一次有效配置并重试。映射文件只在启动时读取，改动后重启服务。
- `SIGTERM` / `SIGINT`：停止监听、取消正在认证的连接、关闭备用及活跃连接，并等待 goroutine 退出。
- `SIGHUP`：立即重新读取 Xray 配置。
- `SIGUSR1`：输出一行 `pool_stats` JSON，含端口、配置是否有效、备用数、现场认证次数、错误数、活跃连接数及上下行字节，不输出地址、账号或密码。`available` 表示配置有效，不代表已探测上游当前健康状态。

```sh
sudo systemctl kill --kill-whom=main --signal=SIGUSR1 upstream-pool
sudo journalctl -u upstream-pool -n 5 --no-pager -o cat
sudo systemctl kill --kill-whom=main --signal=SIGHUP upstream-pool
```

`prepared` 是后台成功补入池的次数；`served` 是成功取到认证连接的次数，可能包含之后 CONNECT 失败的尝试；`misses` 是取用时空池、需要现场认证的次数；`active` 包括本地握手及业务转发。上下行字节统计仅计业务数据，不含 SOCKS5 握手。

如需调节 Go 的 GC 内存目标，可在 systemd 环境中设置 `GOMEMLIMIT`。它是运行时的软目标，不是 RSS 或整个服务的硬上限；应为内核 socket、其他服务和流量峰值留出空间。默认 service 不强制设置未经现场测量的内存上限。
