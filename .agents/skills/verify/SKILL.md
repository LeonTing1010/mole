---
name: verify
description: 验收 Mole 代码和本机安装，或诊断网速、首响与 VPS 性能。
license: MIT
metadata: {author: LeonTing1010, version: '3.0.0'}
---

## 代码验收

在候选仓库根目录用隔离 HOME 和真实 Go 缓存，按需提供本机 sing-box 与地理规则，勿复制凭据。按 AGENTS.md 检查负载。先跑相关测试，再用下列命令验收，`$E` 为本次私有证据目录。

```sh
go vet ./...
bash scripts/verify-performance.sh "${E:?}/mole"
```

逐项检查退出码、改动文件的 gofmt 和 git diff --check。脚本含 Go race、Python unittest 和原生构建。失败先定位，同一关连续失败三次暂停该项。macOS 安装前用 `codesign --verify --strict "$E/mole"`，保留旧文件并核对安装摘要和运行 PID。安装与重连分别授权。

## 网速诊断

先只读核对 `mole leg`、`mole ceiling`、本机链路及并发负载，分清运行档位和下次启动配置。实测时固定目标与字节数，交错比较空闲和负载下的首响、有效吞吐，记录样本、失败与冷暖连接。双路下载看 `scripts/measure-dual.py`，上传看 `docs/performance/2026-12-12-upload-protocol.md`。先确认流量预算与测试范围，保护现有连接，不从单次结果推断限速。
