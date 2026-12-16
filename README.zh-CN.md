<p align="center">
  <img src="web/public/brand/windshare.svg" alt="WindShare" width="84" />
</p>

<h1 align="center">WindShare</h1>

<p align="center">
  即时分享文件和文件夹，端到端加密，无需预先上传到云端。
</p>

<p align="center">
  <a href="https://ws.ourworld.top">官网</a> ·
  <a href="https://github.com/WindShare/windshare/releases">下载</a> ·
  <a href="docs/installation.md">安装</a> ·
  <a href="#自托管">自托管</a> ·
  <a href="docs/cli.md">命令行</a> ·
  <a href="docs/protocol.md">协议</a> ·
  <a href="README.md">English</a>
</p>

---

选中本地文件和文件夹，用 WindShare 生成一个链接发给对方。对方在浏览器里打开链接，就能浏览目录、预览媒体或下载文件，无需安装应用。**分享期间，请保持发送设备在线，并让 WindShare 继续运行。**

<p align="center">
  <img src="docs/assets/one-click-share.svg" alt="框选文件和文件夹，右键选择「用 WindShare 分享」，即可生成一个包含所有选中项的链接。" width="100%" />
</p>

## 主要功能

- **即选即分享**。无需等整个目录扫描完毕。接收方打开目录时，WindShare 才列出其中的内容，并按需读取文件。
- **端到端加密**。文件内容、文件名、大小和连接信令均经过加密。默认情况下，读取密钥位于链接的 `#` 之后，中继节点无法读取明文。
- **按需下载**。接收方可以只下载选中的文件，也可以保存整个文件夹。选择「保存到文件夹」时，支持暂停和续传。
- **优先直连**。优先通过 WebRTC 建立点对点连接，无法直连时自动使用中继节点或 TURN。
- **开源且支持自托管**。可以在 Cloudflare Workers 或自己的 Linux 服务器上部署中继节点。

## 快速上手

### 桌面端

从 [GitHub Releases](https://github.com/WindShare/windshare/releases) 下载适用于 Windows、macOS 或 Linux 的安装包。打开 WindShare，拖入要分享的文件和文件夹，复制链接发给对方。

### 命令行

在 macOS 或 Linux 上任选一种方式安装 `wind`。

```sh
# 使用安装脚本
curl -fsSL https://ws.ourworld.top/get-wind.sh | sh

# 或使用 Homebrew
brew install windshare/tap/wind
```

Windows 命令行安装、校验和验证及源码构建方法见[安装指南](docs/installation.md)。

发送方运行以下命令，用一个链接分享相册和 PDF 文件。下载完成前请保持命令运行。

```sh
wind share ./photos ./report.pdf
```

接收方可直接用浏览器打开链接，也可将下面的 `<link>` 替换为完整链接，在命令行下载。

```sh
wind get "<link>" -o ./downloads
```

如需分开发送链接和密钥（`--split-key`）、只下载指定内容（`--only`）或继续未完成的下载（`wind resume`），请参阅[命令行参考](docs/cli.md)。

## 自托管

> [!IMPORTANT]
> **官方服务器不保证长期可用。** WindShare 由作者利用业余时间维护。若运营成本或个人情况发生变化，官方服务可能中断或停止。长期使用建议自行部署。

- **Cloudflare Workers**。Fork 本仓库，在 GitHub Actions 中配置部署凭据，即可部署私有中继、网页接收端和管理控制台，还可启用托管 TURN。无需自备服务器或在本地构建。详见 [Cloudflare 部署指南](docs/deploy/cloudflare-relay.md)和[中文 API 令牌配置指南](docs/deploy/cloudflare-api-token.zh-CN.md)。
- **Linux 服务器**。通过 Docker Compose 部署 `wsrelay`、Caddy 和 STUN，或从 [GitHub Releases](https://github.com/WindShare/windshare/releases) 下载独立可执行文件。详见 [wsrelay 部署指南](scripts/deploy/wsrelay/README.md)和[原生中继运维指南](relay-rust/crates/relay-native/README.md)。

## 仓库结构

| 路径 | 说明 |
|---|---|
| [`core/`](core/README.md) | 协议、加密、目录、内容和会话逻辑，不依赖网络 I/O（Go） |
| `engine/`、`connectivity/`、`transport/`、`osfs/` | 应用运行时、连接管理、WebRTC 与中继传输、本地文件系统（Go） |
| `cmd/wind/` | [命令行客户端](docs/cli.md) |
| [`desktop/`](desktop/README.md) | 基于 GPUI 的原生桌面应用（Rust + Go 宿主 ABI） |
| [`web/`](web/README.md) | 官网和浏览器接收端（React + TypeScript） |
| `relay-rust/`、[`consoles/`](consoles/README.md) | 原生中继、Cloudflare 中继、网络授权服务和管理控制台（Rust + TypeScript） |

## 开发

环境依赖和完整检查流程见[从源码构建](docs/installation.md#build-from-source)和[验证指南](docs/validation.md)。

```sh
make check        # 快速检查 Rust、桌面端、Go 短测试、Web 和管理控制台
make ci-parallel  # 在本地运行完整的 CI 检查
```

## 文档

- [安装指南](docs/installation.md)涵盖桌面端、命令行安装和源码构建。
- [命令行参考](docs/cli.md)介绍分享、下载、续传以及中继和 TURN 配置。
- [浏览器下载](docs/browser-downloads.md)介绍保存方式、暂停、续传和恢复。
- [协议概览](docs/protocol.md)介绍协议套件 `0x02` 的链接、会话和内容模型。
- [威胁模型](docs/威胁模型.md)说明信任边界和安全保障。
- [验证与 CI](docs/validation.md)列出本地检查和持续集成工作流。

## 许可证

WindShare 采用 [AGPL-3.0-or-later](LICENSE) 许可证。详情见 [NOTICE](NOTICE)。
