# dun-helper 性能基准

[原始审计](audit-report.md) · [专项优化前后对比](optimization-report.md)

## 完整进程与低资源测试

在专用 Linux 测试机上运行。运行器使用 Go、Python 3、Git、util-linux、iproute2、e2fsprogs 和 systemd 的用户态工具。它从 Git 归档构建两版 dun，使用同一个已下载的 sing-box，并在私有网络、进程及挂载命名空间中创建测试配置。低资源实验需要 cgroup v2、loop 设备和启用的 Swap。生产 VPS 继续使用预编译发行版。

从仓库根目录运行，按实际路径填写 sing-box 和输出目录。审计使用官方 Linux amd64 musl sing-box `v1.14.7`。输出包括业务进程采样、请求状态汇总、磁盘阶段采样及版本环境。使用 `sudo` 时，在 `sudo … env` 后传入需要覆盖的测试变量，例如 `sudo --preserve-env=PATH,GOPATH,GOMODCACHE,GOCACHE env DUN_PERF_SOAK_SECONDS=86400 bash …`。

```bash
sudo --preserve-env=PATH,GOPATH,GOMODCACHE,GOCACHE \
  bash perf/run-audit.sh /absolute/path/to/sing-box /absolute/path/to/results
sudo python3 perf/summarize.py /absolute/path/to/results
```

默认使用上游 `v1.1.6` 和当前 `HEAD`。环境变量 `DUN_PERF_UPSTREAM`、`DUN_PERF_HELPER` 可固定其他提交。`DUN_PERF_SERVER_CPU`、`DUN_PERF_CLIENT_CPU` 分别选择服务和发生器的逻辑 CPU。`DUN_PERF_IDLE_SECONDS` 默认为 36，`DUN_PERF_SOAK_SECONDS` 默认为 600。设为 0 可跳过持续负载测试，或设为 86400 执行 24 小时复验。长时间复验会经过证书和规则定时器的更多轮次。测试环境无公网路由，状态使用合成证书、节点和用户。

`DUN_PERF_DISK_ONLY=1 DUN_PERF_DISK_PRESSURE=1` 只执行磁盘实验，并验证只剩约 24 MiB 时预检拒绝切换。为避免覆盖完整实验的结果，磁盘专项复验使用独立输出目录。

`DUN_PERF_SOAK_ONLY=1` 跳过待机和磁盘实验，开始前先用严格的 TLS 校验完成一次真实的用户列表和订阅请求。缺少业务响应或信任链无效时，脚本会终止，避免将握手失败误计为业务负载。

另设 `DUN_PERF_PROFILE_SECONDS=20` 可在独立的持续负载复验中生成本地 `dun.cpu.pprof`。持续负载时长应大于剖析时长加 3 秒。该文件可用 `go tool pprof -top` 查看。临时构建通过信号采样 Go 堆和 goroutine。

采样由两个 dun 构建共用的本地信号探针输出。固定探针开销会体现在两版 goroutine 数，发布态大小以单独编译的无探针文件计算。用相同参数重复跑并比较中位数，结合 CPU 拓扑与限制解读。`memory.current` 包含本实验的文件页缓存和发生器，不能作为 dun 的独立 RSS。

### 优化前后对比

从仓库根目录依次运行。两次都指定同一个基线提交和 sing-box 路径，并使用不同结果目录。保持 CPU、并发度和请求间隔一致。当前工作树的源码可包含未提交的修改。开始运行前保存正在编辑的源码。

```bash
audit_base=1e0313171f9ee7931269427224835343ffdee0c7
audit_singbox=/absolute/path/to/sing-box
audit_output=/absolute/path/to/comparison
audit_fixture_time=$(date -u +%Y-%m-%dT%H:%M:%SZ)
audit_pair() {
  local audit_load=$1 audit_duration=$2 audit_variant
  for audit_variant in baseline worktree; do
    sudo --preserve-env=PATH,GOPATH,GOMODCACHE,GOCACHE \
      env DUN_PERF_HELPER="$audit_base" DUN_PERF_VARIANT="$audit_variant" \
      DUN_PERF_FIXTURE_TIME="$audit_fixture_time" \
      DUN_PERF_SOAK_ONLY=1 DUN_PERF_LOAD="$audit_load" DUN_PERF_SOAK_SECONDS="$audit_duration" \
      DUN_PERF_SERVER_CPU=0 DUN_PERF_CLIENT_CPU=2 DUN_PERF_WORKERS=16 \
      bash perf/run-audit.sh "$audit_singbox" "$audit_output/$audit_load/$audit_variant" || return
    sudo python3 perf/summarize.py "$audit_output/$audit_load/$audit_variant" || return
  done
}
audit_pair mixed 600
audit_pair subscription 45
```

`baseline` 通过 Git 归档构建。`worktree` 将当前单包的 Go 源文件、模块文件和嵌入内容 `login.html` 复制到临时目录后构建。每个结果目录的 `helper-source.sha256` 记录实际输入。两个版本都由基线中的代码生成 100 个总用户的临时测试数据。运行时使用私有的 `/etc`、`/run` 和回环网络，审计脚本及配置在开始时复制到本次运行的临时目录。

`mixed` 交替执行管理 API、正常订阅和无效订阅请求，每个客户端默认在请求间等待 10 ms。`subscription` 只请求最后一个受管用户的 Clash 和 v2ray 订阅，默认发完即发下一次。`DUN_PERF_PAUSE_MS` 可以覆盖请求间隔。`requests.jsonl` 记录总请求、成功订阅吞吐和各响应类别的 P95/P99。延迟从发出请求计到读完整个响应，包含该请求所需的 TLS 握手，分位数使用有界桶的上界近似。`process.jsonl` 记录进程 CPU、RSS/PSS、Go 堆、文件描述符和 goroutine。快速试跑可以设置 `DUN_PERF_SOAK_SECONDS=5 DUN_PERF_COOLDOWN_SECONDS=0`。

使用 `DUN_PERF_IDLE_ONLY=1 DUN_PERF_IDLE_SECONDS=36` 对比三种待机场景。运行同样的 `baseline` 和 `worktree` 两轮，移除 `DUN_PERF_SOAK_ONLY` 并另选结果目录。测试包括单用户、100 个总用户、100 个总用户且已配置独立 HTTPS 但管理 API 停用。每次采样从私有网络的 `/proc/net/tcp` 读取监听状态，待机测试没有管理 API 请求。

```bash
for audit_variant in baseline worktree; do
  sudo --preserve-env=PATH,GOPATH,GOMODCACHE,GOCACHE \
    env DUN_PERF_HELPER="$audit_base" DUN_PERF_VARIANT="$audit_variant" \
    DUN_PERF_FIXTURE_TIME="$audit_fixture_time" DUN_PERF_IDLE_ONLY=1 DUN_PERF_IDLE_SECONDS=36 \
    DUN_PERF_SERVER_CPU=0 DUN_PERF_CLIENT_CPU=2 \
    bash perf/run-audit.sh "$audit_singbox" "$audit_output/idle/$audit_variant" || break
  sudo python3 perf/summarize.py "$audit_output/idle/$audit_variant" || break
done
```

## 四协议对照

使用官方 sing-box amd64 musl 压缩包和 Python 3.9 或更新版本。脚本校验归档的 SHA256，让两版 dun 分别生成配置并比较，然后在仅有回环的网络命名空间中运行客户端和服务端。默认服务端使用逻辑 CPU 2–3，发生器使用 4–5。协议样本由标准输出写出，开头以 `#` 标注测试环境，之后每行是一条 JSON 记录。

```bash
sudo --preserve-env=GOPATH,GOMODCACHE,GOCACHE \
  bash perf/protocol-audit.sh /absolute/path/to/go /absolute/path/to/sing-box-1.14.7-linux-amd64-musl.tar.gz \
  > protocol-audit.jsonl
```

默认五轮成对测试。两版提交可通过 `DUN_PERF_UPSTREAM`、`DUN_PERF_HELPER` 固定。`DUN_PERF_PROTO_SERVER_CPUS`、`DUN_PERF_PROTO_CLIENT_CPUS` 允许按逗号分隔指定两组逻辑 CPU。`DUN_AUDIT_PROTO_ONLY=hy2` 可单测 Hysteria2，`DUN_AUDIT_PROTO_REPEATS=9` 可将重复次数改为九次。协议对照与 128 MiB 连续负载为不同实验。代理流量仅访问命名空间内的测试目标。

对比本次优化时，沿用前面的 `audit_base`，用工作树作为候选。脚本记录实际编译输入和默认四协议配置的校验值。[Hysteria2 同版本对照](protocol-hy2-control.md)

```bash
sudo --preserve-env=GOPATH,GOMODCACHE,GOCACHE \
  env DUN_PERF_UPSTREAM="$audit_base" DUN_PERF_HELPER="$audit_base" DUN_PERF_VARIANT=worktree \
  bash perf/protocol-audit.sh /absolute/path/to/go /absolute/path/to/sing-box-1.14.7-linux-amd64-musl.tar.gz \
  > protocol-optimization-paired.jsonl
```

## Go 微基准

在 Linux 从仓库根目录执行。需要固定本机空闲 CPU 并重复测试时，可在 `go test` 前加 `taskset -c`。下面的测试名匹配本次用户管理与 NAT 审计。

```bash
go test -run '^$' -bench '^(BenchmarkPerfUser|BenchmarkNATOrigin)' -benchtime=400ms -count=5 -benchmem .
```

用户管理负载通过真实 Go handler 和临时文件，NAT 负载经过本地网络与 TLS。测试数据均为合成数据，两种结果的计量范围不同。Linux 上使用本次的诊断脚本或输出文件比较上游同步前后的结果。

```bash
DUN_PERF_USER_RESOURCES=1 go test -run '^TestPerfUserResources$' -count=1 -v .
go test -run '^TestPerfUserMutationRestarts$' -count=1 -v .
```
