# Repository Guidelines

Mailo 是基于 Go 和 MyGo 的 macOS 邮件客户端。各邮箱独立连接和同步，服务器写入仅限已读标记。

## 项目结构

- `cmd/mailo/` 是应用入口。打包时，`cmd/genicon/` 将 `assets/images/mailo.png` 转为应用图标。界面图标定义在 `internal/ui/svg_icons.go`。
- `internal/ui/` 管理窗口和交互，`internal/platform/macos/` 封装钥匙串、系统代理和单实例控制。
- `internal/mail/` 处理邮箱认证和 IMAP，`internal/netx/` 选择连接路径，`internal/sync/` 调度同步，`internal/store/` 管理 SQLite 和偏好设置。
- `internal/render/` 解析和清理邮件，`internal/webview/` 使用隔离的 WKWebView 展示 HTML 正文。`internal/sample/` 提供示例邮件。
- `docs/designs/` 与本地 `docs/plans/` 按编号和文件名配对，例如 `0003-账户接入与代理.md`。Git 忽略计划目录和构建产物 `dist/`。

## 开发与构建

在 macOS 上安装 Xcode 命令行工具和 Go（`go.mod` 当前要求 1.27.4 或更高版本）。从仓库根目录执行以下命令。应用默认支持 macOS 13 及以上版本。

| 命令 | 用途 |
| --- | --- |
| `make run` | 启动桌面客户端 |
| `make build` | 生成可执行文件 `dist/mailo` |
| `make test` | 运行全部 Go 测试并检测数据竞争 |
| `make app` | 生成并签名 `dist/Mailo.app` |
| `make verify-bundle` | 重新打包，检查包结构、签名、最低系统版本及敏感文件残留 |
| `make dmg` | 校验应用包，生成并验证 `dist/Mailo-<提交哈希前六位>.dmg` |

本地打包自动选择签名身份，找不到时使用临时签名。可用 `make dmg SIGN_IDENTITY=-` 复现持续集成的临时签名方式。

## 编码规范

Go 代码使用制表符缩进，遵循 `gofmt` 格式，只调整本次修改的部分。导出名称使用大写开头的驼峰形式，例如 `ParseProxyURL`。文件名使用小写字母，多个单词用下划线分隔。注释用简体中文解释关键决策。

## 测试与安全

采用 Go 标准库 `testing`。测试与实现同包存放，文件以 `_test.go` 结尾，函数以 `Test` 开头。用 `go test ./internal/netx -run '^TestParseProxyURL$'` 单独验证代理链接解析。仓库未设覆盖率门槛。

- 修改网络或同步逻辑时，检查代理失败后不会回退直连，暂停账户后停止联网。
- 修改阅读界面时，检查邮件正文无法调用应用接口，自动标记已读须等正文在前台连续显示半秒。
- 用 `MAILO_CONFIG_DIR` 隔离开发配置和数据库。同一系统用户的所有配置目录共用钥匙串主密钥，请勿删除。凭据加密不覆盖邮件正文和附件缓存。

## 提交与合并请求

沿用提交历史中的简体中文动宾短句，如“调整侧栏文件夹层级缩进与展开箭头位置”。每次提交聚焦一个目的。合并请求建议说明影响范围、验证结果和未验证项，关联相关议题或设计编号。界面变更附脱敏截图，避免泄露邮箱地址、正文和凭据。

## 代理协作

使用简体中文交流。仅在明确要求时创建文档、编写测试、编译或运行代码。提交代码前须取得用户明确许可。
