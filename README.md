<p align="center">
  <img src="assets/images/mailo.png" width="112" height="112" alt="Mailo 应用图标">
</p>

<h1 align="center">Mailo</h1>

<p align="center">一款专注于阅读的 macOS 邮件客户端。每个邮箱都有独立的收件箱和网络设置。</p>

<p align="center">
  <a href="https://github.com/yyzclyang/Mailo/releases">下载</a> ·
  <a href="CHANGELOG.md">更新日志</a>
</p>

## 功能特点

支持 Gmail、Outlook、Hotmail、Live、QQ 邮箱、Foxmail 和网易 163 邮箱。

- **邮箱分组**。把工作和个人邮箱分开摆放，拖动就能换组或排序。收起分组后仍能看到组内未读总数。
- **菜单栏收件**。关掉主窗口后继续收件。点菜单栏的 M 查看未读数，直接打开各个收件箱。
- **三栏阅读**。滚动正文时，主题和发件人留在顶部。支持 HTML、内嵌图片、附件保存和深色模式。
- **[一键复制验证码](docs/designs/0009-邮件验证码一键复制.md)**。在列表里就能复制主题中的验证码，不用打开邮件。正文里的验证码可以在发件人下方复制。
- **离线查阅**。断网时也能阅读和搜索当前文件夹里已缓存的邮件，已读状态会在联网后同步。
- **独立网络设置**。每个邮箱都能单独选择直连、跟随系统、全局代理或自定义代理。

目前支持收件、阅读和同步已读状态，暂不支持写信、回复、转发、移动或删除邮件。

## 下载安装

安装包适用于搭载 Apple 芯片、运行 macOS 13 或更高版本的 Mac。

从 [GitHub Releases](https://github.com/yyzclyang/Mailo/releases) 下载并打开 DMG 文件，把 Mailo 拖到“应用程序”文件夹。首次打开后，点侧栏顶部的 **＋** 添加邮箱。

[添加邮箱与设置代理](docs/designs/0003-账户接入与代理.md) · [邮箱分组](docs/designs/0008-邮箱分组.md) · [快捷键](docs/designs/0002-界面与应用生命周期.md#快捷键)

## 从源码构建

需要 Go 1.27.4 或更高版本，以及 Xcode 命令行工具。

```sh
git clone https://github.com/yyzclyang/Mailo.git
cd Mailo
make verify-bundle
open dist/Mailo.app
```

如需使用 Google 账号登录 Gmail，请在构建前将 Google 桌面客户端的 `GOOGLE_CLIENT_ID` 和 `GOOGLE_CLIENT_SECRET` 写入仓库根目录的 `.env`。未配置时仍可使用 Gmail 应用专用密码。

## 隐私与安全

Mailo 按各邮箱的网络设置连接邮箱服务商，邮件缓存在这台 Mac 上，不经过 Mailo 的服务器。远程图片默认不加载。

登录凭据和代理密码加密保存在本机，主密钥存放在 macOS 钥匙串中。邮件正文和附件缓存不在这项加密范围内。[了解本地存储与钥匙串授权](docs/designs/0004-邮件同步与本地存储.md#本地存储)
