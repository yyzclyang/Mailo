# Repository Guidelines

Mailo 是基于 Go 和 MyGo 的 macOS 邮件客户端。各邮箱独立连接和同步，服务器写入仅限已读标记。

## 项目结构

- `cmd/mailo/` 是应用入口，`cmd/genicon/` 生成应用图标。界面图标定义在 `internal/ui/svg_icons.go`。
- `internal/ui/` 管理窗口和交互，`internal/platform/macos/` 封装钥匙串、系统代理和单实例控制。
- `internal/mail/` 处理邮箱认证和 IMAP，`internal/netx/` 选择连接路径，`internal/sync/` 调度同步，`internal/store/` 管理 SQLite 和偏好设置。
- `internal/render/` 解析和清理邮件，`internal/webview/` 隔离网页正文。
- `docs/designs/` 与本地 `docs/plans/` 按编号和文件名配对，例如 `0003-账户接入与代理.md`。Git 忽略计划目录和构建产物 `dist/`。

## 开发与构建

在 macOS 上使用 `go.mod` 指定的 Go 版本，从仓库根目录执行命令。

| 命令 | 用途 |
| --- | --- |
| `make run` | 启动桌面客户端 |
| `make build` | 生成可执行文件 `dist/mailo` |
| `make test` | 运行全部 Go 测试并检测数据竞争 |
| `make app` | 生成并签名 `dist/Mailo.app` |
| `make verify-bundle` | 重新打包，核对图标、签名及敏感文件残留 |

## 编码与测试

Go 代码使用制表符缩进，遵循 `gofmt` 格式，只调整本次修改的部分。导出名称使用大写开头的驼峰形式，例如 `ParseProxyURL`。文件名使用小写字母，多个单词用下划线分隔。注释用简体中文解释关键决策。

采用 Go 标准库 `testing`。测试与实现同包存放，文件以 `_test.go` 结尾，函数以 `Test` 开头。可用 `go test ./internal/netx -run '^TestParseProxyURL$'` 单独验证代理链接解析。仓库未设覆盖率门槛。重点检查代理故障时禁止回退直连、暂停账户停止联网、邮件正文无法调用应用接口。

## 提交与合并请求

沿用提交历史中的简体中文动宾短句，如“修复账户暂停后自动重连的问题”。每次提交聚焦一个目的。合并请求建议说明影响范围、验证结果和未验证项，关联相关议题或设计编号。界面变更附脱敏截图，避免泄露邮箱地址、正文和凭据。

## 代理协作

使用简体中文交流。仅在明确要求时创建文档、编写测试、编译或运行代码。提交代码前须取得用户明确许可。
