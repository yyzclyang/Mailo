# Mailo 开发指南

Mailo 是基于 Go 和 MyGo 的 macOS 邮件客户端。各邮箱独立连接和同步，服务器写入仅限已读标记。

## 项目结构

- `cmd/mailo/` 是应用入口。`cmd/build/` 负责编译、图标生成、打包和校验。界面图标定义在 `internal/ui/svg_icons.go`。
- `internal/ui/` 管理窗口和交互，`internal/platform/macos/` 封装钥匙串、系统代理和单实例控制。
- `internal/mail/` 处理邮箱认证和 IMAP，`internal/netx/` 选择连接路径，`internal/sync/` 调度同步，`internal/store/` 管理 SQLite 和偏好设置。
- `internal/render/` 解析和清理邮件，`internal/webview/` 使用隔离的 WKWebView 展示 HTML 正文。`internal/sample/` 提供示例邮件。
- `README.md` 介绍产品和安装方法，`CHANGELOG.md` 记录用户能感知的变更，`site/` 存放官网。
- 从[设计索引](docs/designs/0001-产品范围与设计索引.md)查找功能说明。`docs/designs/` 与本地 `docs/plans/` 按编号和文件名配对。Git 忽略计划目录和构建产物 `dist/`。

## 修改功能时注意

- **邮箱分组**只整理邮箱，邮件和搜索范围保持独立。在侧栏编辑分组，设置页沿用相同的分组和顺序，两处分别记住折叠状态。删除分组时保留邮箱和邮件，组内邮箱按原顺序排到未分组邮箱末尾。
- **拖动排序**涉及 `internal/ui/account_order.go` 和 `internal/store/groups.go`。在同一事务里保存归属和顺序。写入失败时从数据库恢复，重载时避免旧数据覆盖后续拖动。菜单和快捷键按完整邮箱顺序排列，折叠分组不改变编号。
- **移除账户**时，只有用户点了「确认移除」才能开始清理。重试也要再次确认。移除期间停止该账户的同步和下载，保留其他账户的编辑内容。移除失败后，只为原先启用的账户尝试恢复同步。
- **已读状态**由 `internal/ui/sync_bridge.go` 按操作顺序写入本地，再同步到服务器。退出时先等账户移除和本地已读写入完成，再限时同步。关闭数据库前还要等分组写入完成。后台任务不能在退出时等待主线程回调。

## 开发与构建

在 macOS 上安装 Xcode 命令行工具和 Go（`go.mod` 当前要求 1.27.4 或更高版本）。从仓库根目录执行以下命令。应用默认支持 macOS 13 及以上版本。

| 命令 | 用途 |
| --- | --- |
| `make run` | 启动桌面客户端 |
| `make build` | 生成可执行文件 `dist/mailo` |
| `make test` | 运行全部 Go 测试并检测数据竞争 |
| `make app` | 生成并签名 `dist/Mailo.app` |
| `make verify-bundle` | 重新打包，检查包结构、签名、`Info.plist` 格式、应用版本、最低系统版本及敏感文件残留 |
| `make dmg` | 校验应用包，生成并验证 `dist/Mailo-<提交哈希前六位>.dmg` |

默认版本只在 `internal/version/version.go` 的 `Current` 中维护。本地可用 `make verify-bundle APP_VERSION=0.2.3` 临时指定版本。发布时请核对[版本标签和更新日志](docs/designs/0006-构建发布与官网部署.md#版本发布)。

本地打包自动选择签名身份，找不到时使用临时签名。可用 `make dmg SIGN_IDENTITY=-` 复现持续集成的临时签名方式。

如需 Google 登录，按 `.env.example` 在根目录的 `.env` 中同时配置 `GOOGLE_CLIENT_ID` 和 `GOOGLE_CLIENT_SECRET`。不要提交凭据或将其写入日志。

## 编码规范

Go 代码使用制表符缩进，遵循 `gofmt` 格式，只调整本次修改的部分。导出名称使用大写开头的驼峰形式，例如 `ParseProxyURL`。文件名使用小写字母，多个单词用下划线分隔。注释用简体中文解释关键决策。

## 测试与安全

测试使用 Go 标准库 `testing`，与实现同包存放。可用 `go test -race ./internal/store ./internal/ui -run '^Test(Group|MigrateV2ToV3)'` 检查邮箱分组和旧库迁移。

- 修改网络或同步逻辑时，检查代理失败后不会回退直连，暂停账户后停止联网。
- 修改阅读界面时，检查邮件正文无法调用应用接口，自动标记已读须等正文在前台连续显示半秒。
- 用 `MAILO_CONFIG_DIR` 隔离开发配置和数据库。同一系统用户的所有配置目录共用钥匙串主密钥，请勿删除。凭据加密不覆盖邮件正文和附件缓存。

## 提交与合并请求

沿用提交历史中的简体中文动宾短句，如“调整侧栏文件夹层级缩进与展开箭头位置”。每次提交聚焦一个目的。合并请求建议说明影响范围、验证结果和未验证项，关联相关议题或设计编号。界面变更附脱敏截图，避免泄露邮箱地址、正文和凭据。

## 代理协作

使用简体中文交流。仅在明确要求时创建文档，在必要时编写测试、编译或运行代码。提交代码前须取得用户明确许可。
