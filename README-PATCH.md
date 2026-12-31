# xboard-node REALITY 后量子补丁版构建说明

## 这是什么

`cedar2025/xboard-node` 的私有 fork，内嵌 Xray 替换为 `TokensZhuanfa/Xray-core`
（含 REALITY X25519MLKEM768 后量子兼容补丁）。

## 为什么存在

1. 上游 cedar2025/xboard-node 自 2026 年 4 月停更，内嵌 Xray 快照不含
   REALITY 后量子修复；现代伪装目标（microsoft.com/apple.com 等）已全面
   启用 X25519MLKEM768 密钥交换，旧 REALITY 无法完成握手。
2. 补丁内容（见 TokensZhuanfa/Xray-core 第二个 commit）：
   - reality 库升级到 v0.0.0-20261108101329-4bb46b2afd8b
   - config.go 胶合层改用 stdlib crypto/mldsa + crypto/ecdh
   - DynamicRecordSizingDisabled 保证记录尺寸稳定
   - 与上游 XTLS/Xray-core main（2026 年 12 月）的实现一致
3. **重要限制：节点不能使用 xtls-rprx-vision flow**。vision 的 unsafe
   内存操作与新版 reality Conn 内存布局不兼容，会导致进程 fatal 崩溃。
   插件和节点配置里 flow 必须为空。

## 构建方式

推送 `v*` 标签触发 GitHub Actions 自动编译 linux/amd64 + linux/arm64
并发布 Release（含 sha256 校验和）。

```
git tag v1.13.1-pq.1
git push origin v1.13.1-pq.1
```

## 本地手动构建

```bash
# 私有模块需要认证: 配置 deploy key 或 token
git config --global url."git@github.com:".insteadOf "https://github.com/"
export GIT_SSH_COMMAND="ssh -i /path/to/deploy_key -o IdentitiesOnly=yes"
export GOPRIVATE="github.com/TokensZhuanfa/*"
go mod tidy
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o xboard-node .
```

## 升级 reality 库的流程

1. 在 TokensZhuanfa/Xray-core 修改 go.mod 中 reality 版本
2. `go mod tidy` 验证编译，提交推送，打新标签（v1.260327.101 递增）
3. 本仓库 go.mod 更新 replace 目标版本号，tidy，提交，打新 release 标签

## 服务器升级

见 `upgrade-node.sh`。生产服务器不要用官方 install.sh 升级，会覆盖补丁版二进制。
