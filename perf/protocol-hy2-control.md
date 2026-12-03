# Hysteria2 四流配对复验

对照组为上游 `b59a86c` 和 helper `1e03131`。运行环境为 Intel i7-7700、Debian 的 WSL2 Linux `6.18.58.1`，使用 Go 1.26.0 构建两版 dun。两边共用通过官方归档 SHA256 校验的 sing-box `1.14.7` amd64 musl。两版生成的 sing-box 配置逐字节相同。服务端固定在逻辑 CPU 2–3，发生器和客户端固定在 4–5。每组分别共享一个物理核，每次复验在只有回环的网络命名空间中运行。[原始记录](results/protocol-hy2-pair-control.jsonl)

每轮启动新的 dun 和 sing-box 进程，按原方法预热、保持 64 条连接，然后依次发送单流 128 MiB 和四流各 32 MiB。共八轮，每轮包含一对相邻的上游与 helper 试验及一对相邻的同版本试验。四组同版本复用上游，四组复用 helper。预先固定随机种子，平衡先后顺序。该轮固定 Gecko 包长范围，服务端 515–1169 字节，客户端 711–1041 字节。较早的复验重新生成夹具，未保存其 Gecko 包长范围。

| 四流指标 | 结果 |
| --- | ---: |
| 跨版本配对样本的各版吞吐中位数，上游 → helper | 147.81 → 163.03 MiB/s |
| 每对 helper / 上游 − 1，中位数与范围 | +6.02%，−27.26% 至 +28.26% |
| helper 吞吐更高的跨版本配对 | 5 / 8 |
| 跨版本每对快值 / 慢值 − 1，中位数与范围 | 14.02%，1.69% 至 37.48% |
| 同版本每对快值 / 慢值 − 1，中位数与范围 | 25.09%，0.09% 至 120.51% |
| 跨版本样本服务端 sing-box CPU 中位数，上游 → helper | 8,160 → 7,400 ms/GiB |
| 跨版本样本客户端 sing-box CPU 中位数，上游 → helper | 7,880 → 7,000 ms/GiB |

同一上游版本的一对从 55.88 变为 123.22 MiB/s，同一 helper 版本的另一对从 126.72 变为 80.93 MiB/s。前一轮观察到的 helper 四流下降在本轮没有稳定重现。跨版本的配对差幅小于本轮同版本对照的波动范围，现有数据无法归因于 helper，也不足以区分宿主调度、QUIC 运行时差异和测试发生器等因素。Hysteria2 转发由 sing-box 完成。两版 dun 在四流传输窗口均无可辨认的 CPU 增量，计数粒度为 10 ms。

从仓库根目录运行，按实际路径填写工具位置。

```bash
sudo --preserve-env=GOPATH,GOMODCACHE,GOCACHE \
  env DUN_PERF_UPSTREAM=b59a86c DUN_PERF_HELPER=1e03131 \
  DUN_AUDIT_PROTO_ONLY=hy2 DUN_AUDIT_PROTO_PAIR_CONTROL=1 DUN_AUDIT_PROTO_REPEATS=8 \
  bash perf/protocol-audit.sh /absolute/path/to/go /absolute/path/to/sing-box-1.14.7-linux-amd64-musl.tar.gz \
  > protocol-hy2-pair-control.jsonl
```

本轮在全部 32 条 JSON 记录输出后，启动脚本因测量期间插入一段指纹记录而报解析错误。已逐项核对记录完整和配对分组。现有脚本在开始执行前会解析完整函数，并将 Python 运行器复制到临时目录。
