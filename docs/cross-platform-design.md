# turntf-speaker 跨平台架构设计文档（macOS / Linux / Windows，Go 渐进路线参考）

> **历史方案，未采用。** 下文的目录和命令对应 [旧版源码](https://github.com/tursom/turntf-speaker/tree/cdd91ab2c6944bbf2686d48e22da256592cfe3da)。当前实现使用 Rust 和 Tauri v2，参见 [设计文档](./rust-rewrite-design.md) 与 [构建和运行说明](./rust.md)。

## 1. 背景与目标

`turntf-speaker` 当前基于 macOS (`darwin/arm64`) 设计和构建，核心由 Go 后台守护进程（`cmd/turntf-speaker` + `internal/*`）与 SwiftUI 菜单栏客户端（`ui/macos`）组成。

本次跨平台设计的目标是将核心能力扩展至 **macOS + Linux + Windows** 三端，同时满足以下约束：

1. **端到端协议完全兼容**：保持既有信令通道（`turntf` `/ws/realtime`、`audio_media_state`、`audio_media_command`）、LAN/Relay 自适应路由与探测机制（`internal/control`、`internal/routing`）、以及 RTP Opus 负载格式（Payload Type `96`、默认 `20ms` 帧长）不变，移动端无需改动。
2. **最大化复用既有纯 Go 核心**：`internal/control`、`internal/routing`、`internal/tunnelpb` 及媒体状态去重/封面处理逻辑保持跨平台共享。
3. **遵循开源项目最佳实践**：不引入需付费商业授权或闭源二次分发的内核驱动；Windows 支持引导安装主流虚拟声卡（如 VB-Cable），同时保留免驱动 WASAPI Loopback 模式；Linux 利用系统原生音频栈动态创建软件虚拟设备，实现零第三方驱动依赖。
4. **分阶段渐进落地**：先打通全平台编译与基础框架，再依次交付 Linux、Windows 后端和跨平台 UI。

---

## 2. 现有架构与跨平台耦合点评估

| 模块 / 包 | 当前状态 | 跨平台复用度 | 主要平台耦合点 |
| --- | --- | --- | --- |
| `internal/control` | 已完成跨平台适配 | 高 | `netwatch_darwin.go` / `netwatch_other.go` 已做好接口隔离，非 Darwin 默认使用 1s 轮询监听网卡变更 |
| `internal/routing` | 纯 Go | 100% 复用 | 无系统调用依赖 |
| `internal/tunnelpb` | 纯 Go Protobuf | 100% 复用 | 无系统调用依赖 |
| `internal/app` | 仅 Unix | 中 | `process.go` 使用 `Setsid`、`syscall.Signal(0)`、`syscall.SIGTERM`（Windows 编译直接报错）；`ipc.go` 绑定 `net.Listen("unix", ...)` |
| `internal/config` | 强偏向 macOS | 中 | 写死 `~/.config/turntf-speaker/pc.yaml`、`"BlackHole 2ch"`，且 `Validate()` 仅允许 `coreaudio/ffmpeg` 与 `media-control/applescript` |
| `internal/features/audio` | 强耦合 macOS | 低 | `SwitchAudioSourceSwitcher` 写死 `SwitchAudioSource`；`FFmpegCapture` 写死 `-f avfoundation`；仅提供 `coreaudio_darwin.go` |
| `internal/features/media` | 强耦合 macOS | 低 | 显式绑定 `MediaControlDriver` / `AppleScriptDriver` / `HIDDriver`；`hid_stub.go` 在非 Darwin 报错；`artwork.go` 的纯 Go `transcodeArtworkFallback` 已可复用 |
| `cmd/turntf-speaker` | 偏 macOS | 中 | `cmdDoctor` 写死检测 `CoreAudio`、`SwitchAudioSource`、`BlackHole 2ch`、`media-control` 与 Homebrew 安装提示 |
| `ui/macos` | SwiftUI / AppKit | 0% | 仅 macOS 可用，但完全通过 `/v1/*` HTTP IPC 与 CLI `config` / `test-connection` 通信，与内核解耦 |

---

## 3. 核心架构决策：各平台虚拟声卡与抓流策略

`turntf-speaker` 的核心使用体验是“**把电脑声音转移到远程音响/手机播放，同时电脑本地不要同步外放**”。各平台音频栈差异较大，不能简单套用单一方案：

```mermaid
flowchart TB
    A["turntf-speaker audio.Module"] --> B{"目标操作系统"}
    B -->|"macOS"| M1["DeviceManager: SwitchAudioSource -> BlackHole 2ch"]
    M1 --> M2["Capture: CoreAudio AUHAL + libopus (ffmpeg avfoundation 兜底)"]
    B -->|"Linux"| L1["DeviceManager: pactl 动态创建 module-null-sink 并设为默认"]
    L1 --> L2["Capture: Pulse/PipeWire 捕获 .monitor (ffmpeg pulse 兜底)"]
    B -->|"Windows"| W1{"audio.switch_device"}
    W1 -->|"true (推荐, 等价 BlackHole)"| W2["DeviceManager: COM PolicyConfig -> VB-Cable"]
    W1 -->|"false (免驱动)"| W3["跳过切换, 直接绑定当前/指定输出端点"]
    W2 --> W4["Capture: 原生 WASAPI 捕获/Loopback (ffmpeg dshow 兜底)"]
    W3 --> W4
```

### 3.1 Windows：为什么“原生抓流 + 推荐安装虚拟声卡（VB-Cable）”是最优解

1. **开源分发与一键自动安装（零认知负担）**
   - 开源桌面工具在 Windows 上通过安装脚本自动安装虚拟声卡非常常见，就像 macOS 版本当前通过 `scripts/install-deps.sh` 自动安装 `blackhole-2ch` 一样。
   - **合规与体验兼顾**：`VB-Cable` 属于免费/捐赠软件而非开源驱动，因此**不在仓库/发行包中二次打包驱动文件**，而是在 `scripts/install-deps.ps1`（以及可选的 Windows 安装器 / `turntf-speaker doctor --fix` / 桌面端首次启动引导）中**全自动完成检测、下载、静默安装与状态检查**，用户只需在系统弹出 UAC 权限确认框时点一次“是”，无需手动找官网、解压或折腾音频面板。
   - **防踩坑保护（自动恢复默认设备）**：VB-Cable 安装完成后，Windows 经常会立刻把系统默认扬声器和默认麦克风自动切到 `CABLE Input` / `CABLE Output`，导致用户误以为“装完之后电脑没声音了”。安装脚本在安装前会记录当前默认输入/输出设备，安装完成后立即自动切回原设备，确保装完依赖后电脑声效如常。
2. **为什么不强制只用“纯 WASAPI Loopback（不切设备）”？**
   - 在 Windows 上，如果直接对物理扬声器（尤其是笔记本内置外放）开启标准 WASAPI Loopback，**一旦用户将系统静音或音量拉到 0，Loopback 采集到的也将是全静音数据**；若不静音，则会出现笔记本和手机同时出声的回声问题。
   - 切换到虚拟声卡（如 `CABLE Input (VB-Audio Virtual Cable)`）后，**本地物理扬声器自动静音、不受硬件音量/静音键影响**，行为模型与 macOS `BlackHole 2ch` 严格一致，能够直接复用 `DeviceManager` 的状态记录与 `saved-audio-device.txt` 崩溃恢复机制。
3. **双模式兼容**
   - 代码层面同时支持 `audio.switch_device`（默认根据平台和配置决定）与 **WASAPI Loopback**：
     - 希望本地彻底静音的用户：安装 VB-Cable，体验与 macOS 完全一致；
     - 拥有闲置 HDMI/DP 音频输出或外接物理旋钮音箱、且不想安装任何驱动的用户：可直接指定空闲设备或关闭设备切换，直接通过 WASAPI Loopback 抓流。

### 3.2 Linux：原生软件虚拟 Sink（零内核驱动安装）

Linux 现代桌面（Ubuntu 22.04+/Fedora/Arch 等）普遍使用 **PipeWire（内置 `pipewire-pulse` 兼容层）** 或 **PulseAudio**。两者均支持通过控制协议在用户态**动态创建空输出设备（Null Sink）**：

- 启动音频模块时创建 `turntf_speaker` 虚拟 Sink，并将其设为默认输出；
- 从对应的 `turntf_speaker.monitor` 监听源直接采集系统混音后的 PCM 音频；
- 模块停止或 Daemon 退出时卸载该虚拟 Sink 并恢复用户原默认输出（并将创建的 `module_id` 持久化到 `state_dir`，崩溃重启时可清理残留模块）。

这种方式在 Linux 上可做到**零外部驱动、开箱即用、本地自动静音**。

---

## 4. 分层详细设计

### 4.1 进程生命周期与本地 IPC (`internal/app`)

#### 4.1.1 进程管理拆分 (`process_unix.go` / `process_windows.go`)

将当前 `internal/app/process.go` 拆分为跨平台公共逻辑 + OS 专属实现：

| 能力 | Unix (`darwin \|\| linux`) | Windows (`windows`) |
| --- | --- | --- |
| 后台脱离启动 (`StartBackgroundDaemon`) | `SysProcAttr{Setsid: true}` | `SysProcAttr{CreationFlags: DETACHED_PROCESS \| CREATE_NEW_PROCESS_GROUP \| CREATE_NO_WINDOW}` |
| 进程存活检测 (`ReadAlivePID`) | `proc.Signal(syscall.Signal(0))` | `windows.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION)` + `GetExitCodeProcess == STILL_ACTIVE`（并结合 IPC 探活防止 PID 复用误判） |
| 优雅停止 (`StopRunningDaemon`) | 先 POST `/v1/shutdown`，超时后发 `syscall.SIGTERM`，再超时 `SIGKILL` | 先 POST `/v1/shutdown`，超时后调用 `proc.Kill()`（Windows 无通用无控制台 `SIGTERM`） |

#### 4.1.2 本地 IPC 传输抽象 (`ipc.go` + `ipc_unix.go` / `ipc_windows.go`)

保持 `/v1/status`、`/v1/logs`、`/v1/shutdown`、`/v1/modules/{id}/{enable,disable,action}` HTTP+JSON 接口语义不变，仅替换底层 `net.Listener` 与客户端 `http.Transport` Dialer：

- **Unix (`darwin \|\| linux`)**：继续使用 Unix Domain Socket（`daemon.sock`，权限 `0o600`）。
- **Windows**：提供两种候选，推荐 **Windows Named Pipe**：
  - 方案 A（推荐）：**Named Pipe**（借助纯 Go 库 `github.com/Microsoft/go-winio`），管道名形如 `\\.\pipe\turntf-speaker-<user-or-config-hash>`。优点是不占用本地 TCP 端口、不受防火墙弹窗或端口冲突影响、支持进程级安全描述符（仅当前用户可访问）。
  - 方案 B（备选）：`127.0.0.1:0` 随机回环端口，将端口与随机 Bearer Token 写入 `state_dir/ipc-endpoint.json`（`0o600`）。优点是零第三方依赖，缺点是需防止其他客户端旧配置兼容问题。

> CLI（`status`/`stop`/`module`）与外部 UI 统一通过 `NewIPCClient(cfg.Daemon)` 拨号，不再暴露 `Unix` 命名限制。

---

### 4.2 配置与路径平台化 (`internal/config`)

#### 4.2.1 平台默认路径与默认值

拆分 `defaults_darwin.go` / `defaults_linux.go` / `defaults_windows.go`（替换当前全局写死的 `DefaultConfigRelPath` 与 `DefaultAudioDevice`）：

| 配置项 | macOS (`darwin`) | Linux (`linux`) | Windows (`windows`) |
| --- | --- | --- | --- |
| 默认配置文件 | `~/.config/turntf-speaker/pc.yaml` | `$XDG_CONFIG_HOME/turntf-speaker/pc.yaml`（回退 `~/.config/...`） | `%AppData%\turntf-speaker\pc.yaml` |
| 默认状态目录 | `~/.local/state/turntf-speaker` | `$XDG_STATE_HOME/turntf-speaker`（回退 `~/.local/state/...`） | `%LocalAppData%\turntf-speaker\state` |
| 默认 IPC 端点 | `<state_dir>/daemon.sock` | `<state_dir>/daemon.sock` | `\\.\pipe\turntf-speaker`（或按配置路径派生哈希后缀） |
| 默认虚拟设备名 | `BlackHole 2ch` | `turntf_speaker` | `CABLE Input (VB-Audio Virtual Cable)` |

#### 4.2.2 `Config` 字段扩展与校验

在 `AudioConfig` 与 `MediaConfig` 中新增必要的可选字段（保持现有 `pc.yaml` 100% 向后兼容）：

- `audio.switch_device` (`*bool`，默认 `true`)：
  - 为 `true` 时，启动/停止执行 `DeviceManager.SwitchToVirtual` / `Restore`；
  - 为 `false` 时（主要服务于 Windows 免虚拟声卡直接 WASAPI Loopback 场景），跳过设备切换，直接从 `audio.device`（或当前默认输出设备）采集。
- `audio.backend` 允许值扩展为：
  - 通用：`"auto"`、`"ffmpeg"`
  - macOS：`"coreaudio"`
  - Linux：`"pulse"`（覆盖 PulseAudio / PipeWire-Pulse）
  - Windows：`"wasapi"`
- `media.backend` 允许值扩展为：
  - 通用：`"auto"`、`"none"`（便于无桌面环境/服务器仅传音频）
  - macOS：`"media-control"`、`"applescript"`
  - Linux：`"mpris"`
  - Windows：`"smtc"`

`Validate()` 校验逻辑应识别所有合法后端名称，并对“当前 OS 显式配置了不兼容后端”的情况（如在 Windows 写 `coreaudio`）返回清晰的错误信息。

---

### 4.3 音频子系统 (`internal/features/audio`)

#### 4.3.1 接口扩展

保留现有的 `DeviceSwitcher` 与 `CapturePipeline` 核心接口，新增可选能力接口 `VirtualDeviceProvisioner` 供 Linux 动态创建/清理虚拟设备：

```go
// Optional interface implemented by switchers that create ephemeral virtual sinks at runtime.
type VirtualDeviceProvisioner interface {
    EnsureVirtualDevice(ctx context.Context, name string) error
    CleanupVirtualDevice(ctx context.Context, name string) error
}
```

`DeviceManager.SwitchToVirtual` 在切换前检测 `switcher` 是否实现 `VirtualDeviceProvisioner` 并调用 `EnsureVirtualDevice`；`Restore` 在切回原设备后调用 `CleanupVirtualDevice`。同时，`CapturePipeline` 若实现了 `CaptureSpec.OnPacket`，仍优先走零 UDP 环回直传路径，降低延迟和丢包概率。

#### 4.3.2 macOS 后端（保持现状 + 文件归位）

- `device_darwin.go`：`SwitchAudioSourceSwitcher`
- `coreaudio_darwin.go` + `coreaudio_stub.go`：保留 `CoreAudioCapture`（AUHAL + `libopus` + `OnPacket` 直传）
- `ffmpeg_darwin.go`：`-f avfoundation -i :<Device>`

#### 4.3.3 Linux 后端 (`device_linux.go`, `capture_linux.go`)

1. **设备切换与虚拟 Sink 管理（`PulseDeviceSwitcher`）**
   - 通过 `pactl`（PulseAudio 与 PipeWire 均原生提供兼容命令行，也可后续替换为纯 Go Pulse 原生协议）实现：
     - `CurrentOutput`: `pactl get-default-sink`
     - `ListOutputs`: `pactl list short sinks`（解析 sink 名称，过滤掉自建 `turntf_speaker` 的恢复兜底候选）
     - `SetOutput`: `pactl set-default-sink <name>`
     - `EnsureVirtualDevice`: 检查 `turntf_speaker` 是否已存在，否则执行
       `pactl load-module module-null-sink sink_name=turntf_speaker sink_properties=device.description="Turntf_Speaker"`
       并将返回的 module index 写入 `<state_dir>/linux-null-sink.id`。
     - `CleanupVirtualDevice`: 读取 `linux-null-sink.id` 并执行 `pactl unload-module <id>`，清除状态文件。
2. **音频捕获（`CapturePipeline`）**
   - **Phase 2 主路径（零 CGO，快速稳定）**：`FFmpegCapture` 使用 `-f pulse -i <sink>.monitor`，复用低延迟 `libopus` + RTP 参数（后续可为 Linux 增加纯 Go `pipewire`/`pulse` 读流 + `libopus` 编码器走 `OnPacket` 直传）。
   - **需要注意的边缘情况**：在 PipeWire 上新建但未连接应用的 `null-sink`，在没有任何播放器出声时 `.monitor` 可能不产生采样（或低频率吐出数据包）。需验证 `-re` / Opus DTX 或周期静音填充策略，避免移动端 jitter buffer 频繁欠载重缓冲。

#### 4.3.4 Windows 后端 (`device_windows.go`, `capture_windows.go`)

1. **设备切换（`WindowsDeviceSwitcher`）**
   - **推荐纯 Go COM 实现（零外部 EXE 依赖）**：通过 `github.com/go-ole/go-ole` + Windows Core Audio APIs：
     - `IMMDeviceEnumerator` 枚举 `eRender` 活跃音频端点及当前默认设备（`GetDefaultAudioEndpoint(eRender, eMultimedia)`）；
     - 调用系统内建 `IPolicyConfig` / `IPolicyConfigVista` COM 接口切换默认播放设备（`SetDefaultEndpoint`）。
   - 这样既不用让用户再额外下载 `nircmd`/`SoundVolumeView`，也能保证按设备 FriendlyName（如 `"CABLE Input (VB-Audio Virtual Cable)"`）精确匹配并恢复。
2. **音频捕获（`WASAPICapture` + `FFmpegCapture` 兜底）**
   - **主方案（`wasapi` 原生捕获）**：
     - 通过 `IAudioClient`（共享模式 `AUDCLNT_SHAREMODE_SHARED`）+ `IAudioCaptureClient` 采集音频：
       - 若目标是物理/虚拟播放端点（如 `CABLE Input` 或当前扬声器），开启 `AUDCLNT_STREAMFLAGS_LOOPBACK` 直接捕获输出混音；
       - 若用户配置了虚拟声卡对应的录音端点（如 `CABLE Output`），也可以普通输入端点模式打开（可在 Loopback 静默时提供更稳定的时钟，具体可测试对比两者稳定性）。
     - **静音时钟补偿（关键设计点）**：Windows WASAPI Loopback 在没有音频流播放时，`GetNextPacketSize` 会返回 0（完全不吐包）。`WASAPICapture` 内部需要按 `FrameDurationMs`（默认 `20ms`）驱动输出环形缓冲：有采集数据时重采样/格式化为 `48kHz stereo` 送入 Opus 编码；若连续无采集帧到达，则按帧间隔补发静音帧（或启用 Opus DTX/定时心跳），确保 RTP 发送节奏平稳。
     - **Opus 编码与封装**：将采集到的 PCM 帧经 Opus 编码后按 RFC 3550 打包为 RTP（Payload Type `96`），直接回调 `CaptureSpec.OnPacket` 发出，彻底绕开 Windows 上本地 UDP 环回和额外的 `ffmpeg.exe` 进程。
       > 依赖提示：若保持 Pure Go / 免 CGO 交叉编译，可选用动态加载随包或系统提供的 `opus.dll`（通过 `syscall.NewLazyDLL`），或研究纯 Go Opus 编码库可行性（音质和低延迟方面建议优先标准 `libopus`，Windows 构建时通过 MinGW CGO 静态编入或随包附带 `libopus-0.dll`）。
   - **兜底方案（`ffmpeg`）**：
     - 在尚未部署 `libopus` 或排查环境问题时，支持 `ffmpeg -f dshow -i audio="CABLE Output (VB-Audio Virtual Cable)"` 走统一 RTP 管线（`BuildFFmpegArgs` 按 OS 生成 `-f dshow`）。注意：`dshow` 只能采集录音端点（如 VB-Cable 的 `CABLE Output`），**无法直接对无录音端点的物理扬声器做 Loopback**，因此原生 `wasapi` 仍是 Windows 主路线。

---

### 4.4 媒体信息与远控子系统 (`internal/features/media`)

#### 4.4.1 统一 Provider 抽象

当前 `media.Module` 直接持有 `MediaControlDriver`、`AppleScriptDriver`、`HIDDriver`。建议重构为平台无关的抽象（同时通过适配器保留既有 macOS 单元测试用例兼容）：

```go
type MediaProvider interface {
    Name() string
    Stream(ctx context.Context, onState func(AudioMediaState)) error // 阻塞直到 ctx 取消或致命错误
    Execute(ctx context.Context, cmd AudioMediaCommand) error
}
```

- **macOS (`provider_darwin.go`)**：把当前的 `MediaControlDriver` -> `AppleScriptDriver` -> `HIDDriver` 三层优先级逻辑封装进 `DarwinProvider`。
- **Linux (`provider_linux.go`)**：实现 `MPRISProvider`
  - **实现方式**：基于纯 Go `github.com/godbus/dbus/v5` 连接 Session D-Bus，发现并跟踪 `org.mpris.MediaPlayer2.*` 服务，优先选择当前 `PlaybackStatus == "Playing"` 的播放器（与 macOS `media-control` 行为一致）。
  - **事件流**：订阅 `org.freedesktop.DBus.Properties.PropertiesChanged` 与 `Seeked` 信号，实时更新 `Title`、`Artist`、`Album`、`DurationMs`、`PositionMs`、`PlaybackRate`、`PlaybackState`。
  - **封面抓取**：解析 `mpris:artUrl`：
    - `file://` 直接读取本地文件；
    - `http://` / `https://`（常见于浏览器/在线播放器）使用带超时与大小上限（如 2MB）的 HTTP GET，并以 URL 作为简单缓存键避免重复拉取；
    - 统一传入现有纯 Go `ProcessArtwork`（[artwork.go](file:///Users/tursom/dev/turntf-speaker/internal/features/media/artwork.go) 中的 `transcodeArtworkFallback` 已自带双线性缩放与透明底转黑 JPEG 编码）。
  - **远控执行**：直接调用 `org.mpris.MediaPlayer2.Player` 的 `Play` / `Pause` / `PlayPause` / `Next` / `Previous` / `Stop` / `SetPosition` 方法，原生支持精确进度条跳转（`seek`）。
- **Windows (`provider_windows.go`)**：实现 `SMTCProvider`
  - **实现方式**：通过 WinRT `GlobalSystemMediaTransportControlsSessionManager`（纯 Go COM/WinRT 互操作，无需 CGO）。
  - **事件流**：订阅 `CurrentSessionChanged`、`MediaPropertiesChanged`、`PlaybackInfoChanged`、`TimelinePropertiesChanged`，并将进度结合 `LastUpdatedTime` 外推，避免无效上报。
  - **封面抓取**：读取 `TryGetMediaPropertiesAsync().Thumbnail` 的 `IRandomAccessStreamWithContentType` 字节流，交给 `ProcessArtwork` 统一转码为 `<= 128KB` JPEG。
  - **远控执行**：调用 Session 的 `TryPlayAsync` / `TryPauseAsync` / `TryTogglePlayPauseAsync` / `TrySkipNextAsync` / `TrySkipPreviousAsync` / `TryStopAsync` / `TryChangePlaybackPositionAsync`；若当前无 SMTC Session，则由 `SendInput` 注入 `VK_MEDIA_PLAY_PAUSE` / `VK_MEDIA_NEXT_TRACK` / `VK_MEDIA_PREV_TRACK` 作为兜底。

---

### 4.5 诊断 (`doctor`)、安装脚本与构建发布

1. **`cmdDoctor` 平台化**（`cmd/turntf-speaker/doctor_darwin.go` / `doctor_linux.go` / `doctor_windows.go`）
   - **macOS**：保持现有 `CoreAudio+libopus`、`ffmpeg`、`SwitchAudioSource`、`BlackHole 2ch`、`media-control` 检测。
   - **Linux**：检测 `pactl` 是否可用及当前音频服务（PipeWire-Pulse / PulseAudio）、`module-null-sink` 支持、`ffmpeg`（含 `pulse` 与 `libopus` 支持）、Session D-Bus 可用性（`DBUS_SESSION_BUS_ADDRESS`）及活跃 MPRIS 播放器。
   - **Windows**：检测虚拟声卡（如 `"CABLE Input (VB-Audio Virtual Cable)"`）是否存在于渲染端点中（未找到时输出 `winget install VB-Audio.VBCABLE` 指引，若 `switch_device: false` 则仅提示为可选）、WASAPI 初始化及 Opus 编码器可用性、WinRT SMTC 会话可用性、`ffmpeg` 状态。
2. **一键依赖安装脚本与自动化策略**
   - `scripts/install-deps.sh`（macOS）：保持现有 Homebrew 安装流。
   - `scripts/install-deps-linux.sh`（Linux）：按发行版（`apt`/`dnf`/`pacman`）自动安装 `ffmpeg`、`pulseaudio-utils`（或 `pipewire-pulse`）。
   - `scripts/install-deps.ps1`（Windows 一键自动安装流程）：
     1. **幂等检测**：先检查系统音频渲染端点（或注册表 `MMDevices\Audio\Render`）中是否已存在 `VB-Audio Virtual Cable`，已安装则直接跳过；
     2. **记录原默认设备**：在安装前读取当前默认播放与录音设备名称，避免 VB-Cable 安装器抢占默认设备造成“装完瞬间没声”；
     3. **自动静默安装 VB-Cable**：
        - 优先调用 `winget install --id VB-Audio.VBCABLE --exact --accept-package-agreements --accept-source-agreements`；
        - 若环境无 `winget` 或源不可用，则自动从脚本维护的官方下载源拉取压缩包、校验哈希、解压并以管理员提权静默参数执行安装（`Start-Process VBCABLE_Setup_x64.exe -ArgumentList "-i","-h" -Verb RunAs -Wait`）；
     4. **恢复原默认设备并自检**：安装完成后立即将系统默认输出/输入还原回原设备，并调用 `turntf-speaker doctor` 验证设备已就绪（仅在极少数驱动未即时刷新时提示重启系统）；
     5. **按需精简依赖**：在 `wasapi` 原生捕获 + 内置 Opus 编码就绪后，`ffmpeg` 在 Windows 下降级为可选兜底项（默认可不装，降低下载耗时和体积）。
   - **首次使用零命令行兜底（Phase 4 集成）**：桌面端/托盘或 `turntf-speaker doctor --fix` 检测到缺少 VB-Cable 时，提供弹窗/交互式确认，一键触发上述安装流，无需用户理解“虚拟声卡”“Loopback”等概念。
3. **交叉编译与发布矩阵**
   - 确保任意阶段下，纯 Go 核心代码在 CI 上执行 `GOOS=linux`、`GOOS=windows`、`GOOS=darwin` 均可编译通过；
   - 带 CGO 的原生优化包（macOS CoreAudio/libopus，或 Windows 原生 WASAPI+Opus 若用 CGO）由对应 OS Runner（GitHub Actions `macos-latest`、`ubuntu-latest`、`windows-latest`）构建发布包。

---

### 4.6 桌面 UI 架构决策：`ui/macos` + `ui/desktop` (Wails v3)

当前 `ui/macos`（SwiftUI）已具备完整的菜单栏 `NSPopover`、状态/日志/设置窗口以及生命周期管理（退出前自动执行 `stop` 恢复声卡），且完全通过 `/v1/*` IPC 与 CLI 解耦，**不包含音频或信令业务逻辑**。因此确定采用**分层保留、共享后端契约**的方案：

1. **macOS：继续保留 `ui/macos`（SwiftUI / AppKit）**
   - 保留原生菜单栏动态标题、`NSPopover` 交互手感与低内存占用，零回归风险；继续沿用 `scripts/build-all.sh` 构建 `TurntfSpeaker.app`。
2. **Windows / Linux：采用 Wails v3 (`ui/desktop`)**
   - **原生系统托盘与 Popover 体验**：利用 Wails v3 内置的 `SystemTray` 管理器与窗口附着能力（点击托盘切换/定位轻量状态窗，支持深浅色图标与完整上下文菜单），复刻 macOS 菜单栏工具的交互模式；
   - **架构隔离（独立子模块，避免污染 CLI 构建）**：`ui/desktop` 使用独立的 `go.mod`（或仅限桌面构建的独立入口，通过 local `replace` 复用主模块的 `internal/app` IPC 客户端、`internal/config` 与连接测试逻辑），保证无头 Linux/服务端编译 `cmd/turntf-speaker` 时不引入任何 WebKitGTK / GUI 依赖；
   - **维持 UI 与 Daemon 解耦**：桌面端与 `ui/macos` 遵循相同的交互边界——通过本地 IPC（Named Pipe / Unix Socket）查询 `DaemonSnapshot`、下发模块/动作指令、读取日志；在用户主动退出桌面端时优雅停止后台 Daemon 并恢复原声卡；
   - **首次引导整合**：在 Windows 上检测到缺少 VB-Cable 且 `switch_device` 开启时，直接在 UI 中提供“一键安装虚拟声卡”按钮，调用 `install-deps.ps1` / 提权安装流并自动还原默认设备。
   - **Linux 运行时依赖提示**：打包与安装脚本需声明 `webkit2gtk`（如 `libwebkit2gtk-4.1`）及托盘协议库（`libayatana-appindicator3`；GNOME 桌面需开启 AppIndicator 支持）。

---

## 5. 分阶段实施路线与验收标准

### Phase 1：跨平台基础设施抽离（优先、低风险）
- **改动范围**：
  - `internal/app`：`process.go` 拆分为 `process_unix.go` + `process_windows.go`；`ipc.go` 抽象传输层并补齐 Windows Named Pipe（或回环 Token HTTP）。
  - `internal/config`：拆分 OS 默认路径与默认音频设备，扩展 `Validate()` 合法后端列表，补充 `audio.switch_device` 配置项。
  - `internal/features/audio/capture.go`：拆出 OS 专属 `ffmpegInputArgs`，解除 `-f avfoundation` 硬编码。
  - `cmd/turntf-speaker/main.go`：拆分 `cmdDoctor` 与平台相关构建逻辑。
- **验收标准**：
  - `GOOS=linux go build ./...`、`GOOS=windows go build ./...`、`go test ./...` 在当前 macOS 开发机全部直接通过。

### Phase 2：Linux 端完整支持
- **改动范围**：
  - 实现 `PulseDeviceSwitcher`（含 `module-null-sink` 自动创建/销毁与崩溃清理）；
  - 打通 `ffmpeg -f pulse`（及可选原生 PipeWire/Pulse + `libopus`）；
  - 实现基于 D-Bus 的 `MPRISProvider`（状态监听、远控、`seek`、封面抓取与压缩）；
  - 完善 `doctor_linux.go` 与 `scripts/install-deps-linux.sh`。
- **验收标准**：
  - 在 PipeWire（Ubuntu 24.04 / Fedora）与 PulseAudio 环境实测：启动后系统自动切换至虚拟 Sink、本地无声音、手机端正常播放 Opus 音频并显示歌名/封面，手机控制上一首/下一首/进度跳转生效，异常 `kill -9` 后重启自动清理残留 Sink 并恢复默认扬声器。

### Phase 3：Windows 端完整支持
- **改动范围**：
  - 实现基于 COM `IMMDeviceEnumerator` + `IPolicyConfig` 的 `WindowsDeviceSwitcher`；
  - 实现原生 `WASAPICapture`（支持渲染端点 Loopback 与录音端点输入，带 `20ms` 静音时钟补偿与 `OnPacket` 直传）及 `ffmpeg -f dshow` 兜底；
  - 实现基于 WinRT `SMTC` 的 `SMTCProvider` + `SendInput` 媒体键兜底；
  - 完善 `doctor_windows.go`（VB-Cable 自动检测与一键修复入口）及 `scripts/install-deps.ps1`（全自动静默安装 + 安装后恢复原默认设备）。
- **验收标准**：
  - 分别验证“安装 VB-Cable + 自动切设备（本地完全静音）”与“`switch_device: false` 免驱动 WASAPI Loopback”两种模式；
  - 验证系统休眠唤醒、耳机拔插切换、进程崩溃恢复默认设备、SMTC 歌曲元数据/封面同步与 `seek` 控制。

### Phase 4：Windows / Linux 桌面端 (`ui/desktop`) 与发布自动化
- **改动范围**：
  - 新增 `ui/desktop`（Wails v3 + 系统托盘 + 状态/日志/设置/VB-Cable 引导前端），复用主仓 Go IPC 与配置逻辑；
  - 保留 `ui/macos` 构建流，补充 GitHub Actions 三平台自动化构建与安装包（`.app`/`.dmg`、Windows 安装包/便携包、Linux 二进制/AppImage or `.deb`）发布。
- **验收标准**：Windows / Linux / macOS 均提供带托盘 UI 的开箱即用发行包与一键依赖安装脚本。
