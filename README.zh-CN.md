# Codex 自动停用与恢复

简体中文 | [English](README.md) | [更新日志](CHANGELOG.zh-CN.md)

v0.5.0 将原额度调度器精简为停用恢复插件。**账号选择由 CPA 负责；插件不查询额度、不发送测试请求。**

## 处理规则

1. 正常 Codex 请求返回明确的 `429 usage_limit_reached`，且带有有效的未来重置时间时，插件将对应账号设为 `disabled: true`。
2. 到上游返回的重置时间后，插件重新启用账号，显示“已启用，待验证”。
3. 下一次正常请求成功后，显示“已确认恢复”；再次明确报额度耗尽且带有效重置时间，则再次停用。
4. 没有有效重置时间时交给 CPA 的冷却机制，插件不猜时间、不写停用。
5. 普通限流、超时、服务器错误和登录失效交给 CPA。人工或其他组件停用的账号不接管；凭据变化后停止自动写入并提示人工处理。

Free、Plus 都按账号实际返回的重置时间处理，不根据套餐写死等待时长。

后台独立计时，关闭页面不影响到期重新启用。插件只修改认证文件的 `disabled` 字段，保留其他内容；重新启用后尽力清除该账号的 CPA 冷却，失败则继续由 CPA 处理。

## 安装

在 CPA 插件商店添加自定义源：

```text
https://raw.githubusercontent.com/frlp7000/cpa-plugin-codex-quota-scheduler/fix/quota-recovery-and-routing/registry.json
```

选择 **Codex 自动停用与恢复 (frlp)**，确认版本为 **0.5.0**。

也可从 [GitHub Releases](https://github.com/frlp7000/cpa-plugin-codex-quota-scheduler/releases/latest) 下载对应安装包。本 Fork 提供 Linux/amd64 和 Windows/amd64 预编译包，以及 `checksums.txt` 校验文件。

手动安装时按 **运行 CPA 的服务器** 系统和 CPU 架构选择压缩包，将根目录中的 `.so` 或 `.dll` 放入对应插件目录，例如 `plugins/linux/amd64/`，然后重启 CPA。

沿用插件 ID `codex-quota-scheduler`，升级时替换原版；不要同时启用原版和本 Fork 的两个库文件。

## CPA 配置

```yaml
plugins:
  enabled: true
  configs:
    codex-quota-scheduler:
      enabled: true
      priority: 1
```

这里的 `priority` 是插件加载优先级。账号优先级、权重和路由策略继续在 CPA 中设置，插件不参与账号选择。

插件页面只保留四项设置：

```yaml
enable_managed_quota_disable: true
max_log_entries: 200
log_retention: 24h
lifecycle_event_limit: 50
```

关闭自动停用后不再新增停用，已有插件停用记录仍按计划重新启用，避免账号被遗留在停用状态。

## 页面

- **账号状态**：插件停用、已启用待验证、已确认恢复、人工停用和异常记录；显示计划启用时间与倒计时。
- **处理日志**：停用、到期启用、正常请求验证、缺少重置时间时交回 CPA，以及认证文件写入失败。
- **设置**：自动停用开关、日志条数、保留时间和每账号历史条数。

嵌入 CPA 时使用顶部标签，不再增加第二层侧栏。刷新状态只读取 CPA 账号元数据和插件记录。

CPA 管理接口仍要求管理密钥。当前管理中心不向 iframe 提供登录状态，插件保留紧凑授权入口；可复用此前在插件中记住的密钥。密钥只发送给当前 CPA 地址，默认不保存。

## 升级与记录

新状态保存在系统用户配置目录的 `CLIProxyAPI/codex-quota-scheduler/recovery.json`。使用原有插件配置目录，自动导入 v0.4.x 的托管停用记录和必要设置，原文件保持不变。

重启后继续使用已保存的重置时间。凭据指纹不匹配时不自动重新启用。旧记录缺少重置时间时显示“需要人工处理”，避免猜测恢复时间。

状态文件保存账号标识、时间、凭据哈希和处理日志，不保存 access token、refresh token 或管理密钥。

## 开发

需要 Go 1.26、CGO 和 C 编译器。

```bash
make test
make vet
make package VERSION=0.5.0
```

管理页脚本检查：

```bash
DUMP_PAGE_SCRIPT=/tmp/recovery-page.js go test -run TestDumpPageScript .
node --check /tmp/recovery-page.js
```

Windows x64 交叉编译示例：

```bash
CC=x86_64-w64-mingw32-gcc make package VERSION=0.5.0 GOOS=windows GOARCH=amd64
```

## 来源与许可

本 Fork 基于 [JefferyZhang2019/cpa-plugin-codex-quota-scheduler](https://github.com/JefferyZhang2019/cpa-plugin-codex-quota-scheduler)，复用原有 ABI、认证文件读取、凭据指纹和跨平台原子文件替换逻辑。MIT 许可见 [LICENSE](LICENSE)。
