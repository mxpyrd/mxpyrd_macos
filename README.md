# mxpyrd_macos — 墨雪飘影远程 macOS 控制端

在 Mac 上控制装了「墨雪飘影远程」的 **Windows 电脑**和**安卓手机**。

- 只做**控制端**：Mac 去控制别人；**不支持 Mac 被控**。
- 主仓库：CNB <https://cnb.cool/mxpy/lan_rd_macos>；GitHub <https://github.com/mxpyrd/mxpyrd_macos> 是构建与发布用的副本（macOS 程序只能在 Mac 上编译，用 GitHub Actions 的 macOS 构建机）。
- 官网 <https://rd.mxpy.cn>　作者 墨雪飘影　漏洞报告 <https://v.mxpy.cn>
- 许可证：GPL-3.0（见 LICENSE）

## 版本历史

| 版本 | 日期 | 说明 |
|---|---|---|
| 0.3.0 | 2026-12-01 | 测试中：剪贴板自动同步（Mac 复制直接在对方 Ctrl+V）；状态栏；日志每天一个文件；默认清晰画质、60 帧；解码不压帧。 |
| 0.2.0 | 2026-12-01 | 测试中：一个窗口多标签同时连多台；播放 Windows 电脑的声音（Opus，只播前台标签）。 |
| 0.1.0 | 2026-12-01 | 第一版（测试中）：控制 Windows 电脑和安卓手机，鼠标键盘直通、VideoToolbox 硬件解码、全屏、剪贴板。 |

详细说明见「版本记录.md」，使用方法见「使用说明.txt」。

## 能做什么

| 功能 | 说明 |
|---|---|
| 多标签 | 一个窗口同时连多台（最多 8 台），顶部标签栏切换；只有前台标签接收键盘鼠标，断开的标签自动关闭 |
| 声音 | 播放 Windows 电脑的声音（电脑端 v1.19 起），libopus 解码 + AVAudioEngine 播放；只播前台标签，工具栏喇叭单独开关 |
| 连接方式 | 局域网填 IP 直连；公网填 9 位 ID（P2P 优先，不通自动走服务器中转），与电脑端、手机端同一套协议 |
| 画面 | H.264 / H.265，macOS VideoToolbox 硬件解码，窗口内等比缩放、全屏 |
| 鼠标 | 左 / 右 / 中键、拖动、滚轮（鼠标滚轮和触控板双指滑动都行），远程光标形状跟随对方 |
| 键盘 | 按物理键位直通（中文用对方的输入法打）；⌘ 默认当 Ctrl（⌘C / ⌘V = Ctrl+C / Ctrl+V），设置里可改成 Win 键 |
| 状态栏 | 画面下方显示路线、延迟、分辨率、帧率、码率、编码、解码，悬停看详情、单击复制（同 Windows 端） |
| 日志 | 每天一个文件，保留 7 天、最多 100 MB |
| 剪贴板 | 双向自动同步：对方复制的文字自动到 Mac，Mac 复制的文字自动到当前标签的电脑（设置可关）；「输入文字…」可直接发中文 |
| 控制电脑 | Ctrl+Alt+Del、任务管理器、显示桌面、锁定对方、画质、切换显示器 |
| 控制手机 | 对方是安卓手机（手机端 v0.4.0 起「让电脑控制本机」）时工具栏多出「返回」「主页」「最近任务」 |

兼容性：只能连接电脑端 v1.29.0 及以后、手机端 v0.4.0 及以后；公网需要服务端 v1.2.0（mxpyrd-server）。

## 目录

```
core/                 Go 核心（与手机端同一份协议代码，去掉了被控部分）
  mobile/             gomobile 导出给 Swift 的接口（Session、Listener …）
  internal/           session / transport / dgram / hostnet / audio（同步自电脑端）
app/                  Flutter 界面
  lib/tabs.dart       主窗口：主页标签 + 每台远程一个标签
  lib/remote.dart     远程画面：鼠标键盘、工具栏、声音开关、全屏
  lib/keymap.dart     Mac 键位 -> Windows 虚拟键码
  macos/Runner/MainFlutterWindow.swift   原生部分：调用 Go 核心（每个标签一个会话）、VideoToolbox 解码、AVAudioEngine 放声音、钥匙串、防休眠
scripts/build-macos.sh       在 Mac 上一键构建 dmg（GitHub Actions 也跑它）
scripts/setup-toolchain.sh   Linux 开发环境（Go + Flutter），.ide/Dockerfile 内联了同一份脚本
.github/workflows/macos.yml  GitHub Actions：推分支出测试包，推 v* 标签发预发布
.ide/Dockerfile              CNB 云开发镜像（自包含，含 openssh-server）
```

## 构建

### 在 Mac 上

需要 Xcode（含命令行工具）、Go 1.26、Flutter 3.50.1：

```bash
scripts/build-macos.sh                 # 产物 dist/mxpy_rd_macos_universal_v<版本>.dmg
SUFFIX=-test1 scripts/build-macos.sh   # 测试包加后缀
```

脚本先下载并编译通用静态 libopus 1.5.2（校验 sha256，放 `build/opus/`，声音解码用），再做三件事：`gomobile bind -tags opus -target=macos` 把 Go 核心编成 `Mxpyrdcore.framework`（arm64 + x86_64，放到 `app/macos/Frameworks/`）→ `flutter build macos --release`（通用二进制）→ 临时签名（ad-hoc）并用 `hdiutil` 打成 dmg。

### 用 GitHub Actions

GitHub 仓库收到推送后自动在 `macos-latest` 上跑 `scripts/build-macos.sh`：

- 推分支：出测试包（文件名带 `-test`），在该次运行页面的 Artifacts 里下载，保留 14 天；
- 推 `v*` 标签：编译并作为预发布上传到 GitHub Release；
- 也可以在 Actions 页面手动 Run workflow，填测试包后缀。

工作流只用 GitHub 自带的 `GITHUB_TOKEN`，不需要额外配置 Secret。

### CNB 云开发环境

`.ide/Dockerfile` 装好 Go、Flutter 和 openssh-server，可以写代码、跑 `flutter analyze` 和 `go test ./mobile/...`；Linux 上编不出 macOS 程序，编译交给 Mac 或 GitHub Actions。

```bash
cd core && go test ./mobile/ ./internal/session/
cd app && flutter pub get && flutter analyze
```

## 已知限制

- 没有苹果开发者证书，程序是临时签名（未公证）：第一次打开需在 Finder 里右键「打开」，或在终端执行 `xattr -dr com.apple.quarantine /Applications/墨雪飘影远程.app`。
- macOS 15 起连接局域网会弹「允许查找本地网络上的设备」，请点允许，否则局域网 IP 直连会失败。
- 被 macOS 自身占用的快捷键（⌘Q 退出、⌘Tab 切换程序、⌘H 隐藏、⌘空格 等）不会发到对方。
- 不支持：Mac 被控、文件传输、安卓手机被控时的声音。
- 记住的密码存在系统钥匙串；临时签名每个版本都不同，升级后第一次读取可能弹钥匙串授权，选「始终允许」即可。
