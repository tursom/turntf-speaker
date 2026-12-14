# turntf-speaker Rust 重构与 turntf-rs 升级设计文档

> 本文档为 `turntf-speaker` 迁移至 **Rust + `turntf-rs` + Tauri v2** 的跨平台（Linux / Windows / macOS）架构与实施蓝图，主要面向在 Linux 开发机上推进开发与协议对拍。
>
> **迁移说明**：当前仓库只保留 Rust 和 Tauri v2 实现，构建、运行与测试请见 [rust.md](./rust.md)。下文对照的 Go 和 SwiftUI 源码可在 [cdd91ab](https://github.com/tursom/turntf-speaker/tree/cdd91ab2c6944bbf2686d48e22da256592cfe3da) 查阅，[Go 增量适配方案](./cross-platform-design.md) 仅供历史参考。

---

## 1. 决策背景与重构目标

### 1.1 为什么选择 Rust 重写
1. **同步演进 [`turntf-rs`](https://github.com/tursom/turntf-rs)**：仓库作者计划借此机会升级并长期维护 Rust 版 `turntf` SDK，`turntf-speaker` 正好作为 `turntf-rs` 与隧道协议在复杂桌面端场景下的参考实现。
2. **三端系统原生 API 亲和度高**：
   - **Windows**：官方 `windows` crate 对 WASAPI、COM (`IMMDeviceEnumerator` / `IPolicyConfig`) 与 WinRT (`SMTC`) 提供完整强类型绑定；
   - **Linux**：`zbus` (D-Bus MPRIS2) 与 `pipewire` / `libpulse-binding` 生态成熟，无需长期依赖外部 CLI 子进程；
   - **实时音频管线**：Rust 无 GC 停顿，音频采集 → 重采样 → Opus 编码 → RTP 发送链路时延更可控。
3. **桌面客户端统一**：基于 **Tauri v2** 可用单一代码库同时提供 Linux / Windows / macOS 原生系统托盘、弹出面板与安装包分发。

### 1.2 核心约束（协议零破坏）
- **移动端零改动**：严格保持既有线协议（`turntf` `/ws/realtime`、`tunnel-v1alpha1`、`TA-PING` / `TA-PONG`、`audio_lan_*`、`audio_media_*`、RTP Opus `PT=96`）不变，与现有手机端直接互通。
- **配置与交互平滑迁移**：继续兼容现有 `pc.yaml` 结构、CLI 子命令（`run`/`toggle`/`stop`/`status`/`module`/`init-config`/`config`/`test-connection`/`doctor`）以及本地 HTTP+JSON `/v1/*` IPC 语义。

---

## 2. 第一部分：`turntf-rs` 升级与隧道协议对齐

对照当前 Go 版依赖（`github.com/tursom/turntf-go v0.1.14` 与 `github.com/tursom/turntf-port-forward v0.1.3`），`turntf-rs` 需要先补齐以下能力面（详见现网调用方 `internal/control/bus.go` 与 `internal/control/relay.go`）。

### 2.1 `turntf-rs` SDK 需对齐的核心能力

| 能力域 | Go 侧对照接口 / 类型 | Rust (`turntf-rs`) 设计要点 |
| --- | --- | --- |
| 连接与鉴权 | `turntf.Config` (`BaseURL`, `Credentials`, `RealtimeStream: true`, `TransientOnly: true`) | 基于 `tokio-tungstenite` 连接 `/ws/realtime`；支持 `login_name` 或 `node_id + user_id` + `password`（`plain`/`hashed` 透传语义需与 Go `HashedPassword` 一致） |
| 身份与引用 | `LoginInfo`, `UserRef`, `SessionRef` | `UserRef { node_id: i64, user_id: i64 }`、`SessionRef`（用于填进 `TunnelEnvelope.source_session`）与当前登录态查询 |
| 游标存储 | `CursorStore` / `NewMemoryCursorStore()` | 定义异步或无锁 `CursorStore` trait，内置 `MemoryCursorStore` |
| 路由投递模式 | `SendPacketInput`, `DeliveryModeRouteRetry`, `DeliveryModeBestEffort`, `RelayAccepted` | `RouteRetry` 用于信令 JSON 与隧道控制帧（Open/Close）；`BestEffort` 用于高频 UDP 音频转发包 |
| 收包与登录事件 | `Handler` (`OnLogin`, `OnPacket`, `OnMessage`) | 提供回调 trait 或 `tokio::sync::broadcast` / `mpsc` 事件流，清晰区分文本 JSON 载荷与二进制载荷 |
| 结构化错误 | `*turntf.ServerError` | 保留服务端错误码与消息，便于识别鉴权失败等不可重试错误并立即中止重试 |
| 集群与重连 | `SignalingBus` 多节点轮询（`internal/control/bus.go`） | 可内置在 SDK 或由上层 `SignalingBus` 封装：单节点尝试超时（`5s`）、失败切换下一节点、全失败后指数退避（`1s` 起步，上限 `30s`），并在重连/网卡切换时主动触发重连 |

### 2.2 `tunnel-v1alpha1` 隧道协议（`turntf-port-forward-rs`）

可作为 `turntf-rs` Workspace 的独立 sub-crate（例如 `turntf-port-forward`），核心协议契约如下：

1. **二进制帧魔数前缀**：
   - `PACKET_MAGIC: [u8; 5] = [0x00, b'T', b'P', b'F', 0x01]`
   - 所有经 `/ws/realtime` 发送的二进制 `Packet` 以 `PACKET_MAGIC || protobuf(TunnelEnvelope)` 编码；接收端按前 5 字节匹配分发至隧道层，其余 JSON 包交由业务信令分发器。
2. **Protobuf Schema（`prost` 编译 `turntf.portforward.v1`）**：
   - `Network`: `NETWORK_UNSPECIFIED = 0`, `NETWORK_TCP = 1`, `NETWORK_UDP = 2`
   - `SessionRef`: 对齐 `turntf::SessionRef`
   - `TunnelEnvelope`: `source_session`, `association_id` (16 字节随机 UUID/bytes), 以及 `oneof` 负载：`OpenRequest` (`network = NETWORK_UDP`, `remote_rule`)、`OpenResponse`、`Data`、`HalfClose`、`Close`
3. **UDP Relay 客户端状态机**：
   - 维持 `association_id` 会话映射与握手超时（默认 `10s`）、UDP 空闲超时（默认 `2m`）；
   - 登录会话变化（`OnLogin`）时自动重建/刷新隧道关联；
   - 关闭时发送 `Close` 包（`RouteRetry`），常规音频数据包使用 `BestEffort`。

---

## 3. 第二部分：`turntf-speaker` Rust Workspace 架构

### 3.1 仓库与 Crate 划分

建议在当前仓库新开重构分支（开发期间暂留 Go 代码与单测作为线协议对照，确认功能与回归测试对齐后再清理旧代码或切为主分支）：

```text
turntf-speaker/
├── Cargo.toml                      # Cargo Workspace root
├── crates/
│   ├── speaker-protocol/           # 线协议数据结构与编解码（零系统依赖）
│   ├── speaker-config/             # pc.yaml 配置模型、校验、向后兼容与 OS 默认路径
│   ├── speaker-routing/            # TA-PING/PONG 探测、RELAY<->DIRECT 状态机、网卡监听
│   ├── speaker-audio/              # Audio traits、Opus/RTP 管线、各 OS 采集与设备切换实现
│   ├── speaker-media/              # MediaProvider trait、状态去重/外推、封面处理、各 OS 后端
│   └── speaker-daemon/             # Module 编排、LogRing、Local IPC 服务、CLI 入口
├── apps/
│   └── speaker-desktop/            # Tauri v2 桌面端（系统托盘 + Popover + 设置/诊断 UI）
├── ui-web/                         # Tauri 前端页面（TypeScript + Vite）
└── scripts/
    ├── install-deps.sh             # macOS 依赖脚本
    ├── install-deps-linux.sh       # Linux 开发/运行依赖安装脚本
    └── install-deps.ps1            # Windows 全自动静默安装 VB-Cable + 恢复默认设备脚本
```

```mermaid
flowchart TB
    Desktop["apps/speaker-desktop (Tauri v2 + Tray)"] -->|IPC / Shared Client| Daemon["crates/speaker-daemon (CLI + IPC + Module Manager)"]
    Daemon --> Config["crates/speaker-config"]
    Daemon --> Audio["crates/speaker-audio"]
    Daemon --> Media["crates/speaker-media"]
    Audio --> Routing["crates/speaker-routing"]
    Audio --> Proto["crates/speaker-protocol"]
    Media --> Proto
    Routing --> Proto
    Daemon --> TurntfSDK["turntf-rs + turntf-port-forward-rs"]
    Routing --> TurntfSDK
```

---

## 4. 各核心 Crate 详细设计与线协议对拍基准

### 4.1 `speaker-protocol`（线协议不变量）

该 Crate 保持纯 Rust 无 OS 依赖，直接从现有 Go 代码平移并移植全部单元测试：

1. **LAN 发现信令**（对应 `internal/features/audio/signaling.go`）：
   - `audio_lan_discover`: `{ type, request_id, source_ip, timestamp_ms }`
   - `audio_lan_info`: `{ type, request_id, lan_ips, audio_udp_port, probe_udp_port, timestamp_ms }`
   - 缺省端口：`audio_udp_port = 5000`、`probe_udp_port = 5002`；解析时过滤非法/未指定/组播 IP 并去重保序。
2. **LAN UDP 探测帧**（对应 `internal/routing/probe.go`）：
   - 请求：`"TA-PING <seq> <unix_ms>"`
   - 响应：`"TA-PONG <seq> <unix_ms>"`（严格校验 `seq` 与 `unix_ms` 一致）。
3. **媒体状态与远控信令**（对应 `internal/features/media/protocol.go`）：
   - `audio_media_state`: `type`, `active`, `playback_state` (`playing`/`paused`/`stopped`), `title`, `artist`, `album`, `app`, `duration_ms`, `position_ms`, `playback_rate`, `timestamp_ms`, `artwork_hash`, `artwork_mime_type`, `artwork_data`
   - `audio_media_command`: `type`, `request_id`, `command` (`play`/`pause`/`play_pause`/`next`/`previous`/`stop`/`seek`/`sync`), `position_ms`, `timestamp_ms`
   - **安全与去重规则**：
     - 仅接收来源 `UserRef == peer.server_user` 的远控指令；
     - `ShouldPublishState` 规则：仅当 `active`/`playback_state`/元数据/倍率/`artwork_hash` 发生变化，或实测进度回退 `> 500ms`、或与基于时间戳外推值的偏差 `> 2000ms` 时才发送，避免无效心跳风暴；
     - 封面压缩规则（`artwork.go`）：限制最大边长 `256px`、双线性缩放、透明通道铺黑底转 JPEG（quality `80`）、上限 `128 KiB`，计算 `SHA-256` hex 作为 `artwork_hash`（使用纯 Rust `image` crate，彻底摆脱跨平台差异）。
4. **RTP Opus 负载格式**（对应 `internal/features/audio/coreaudio_darwin.go`）：
   - 固定 `48000 Hz` 立体声（2 channels），默认 `20ms` 帧长（960 samples/ch，支持 `5/10/20/40/60 ms`），默认码率 `96k`（合法范围 `6000..510000 bps`）；
   - 12 字节标准 RFC 3550/7587 RTP 头：`V=2 (0x80)`、`PT=96 (0x60)`、16-bit 大端递增序列号、32-bit 大端时间戳（按每帧采样数累加）、随机 `SSRC`。

### 4.2 `speaker-routing`（自适应路由）

- 维护 `RouteMode::Relay` vs `RouteMode::Direct` 与 `OverrideMode`（`auto` / `force_relay` / `force_direct`）。
- 滞回参数默认值：`interval = 2s`、`timeout = 300ms`、`direct_threshold_rtt = 80ms`、`up_success_count = 2`、`down_fail_count = 3`。
- 使用 `arc-swap` 或原子状态实现**无锁热切换发送目标**（在 `DIRECT` UDP socket 与 `RELAY` 通道之间瞬间切换，绝不中断或重启音频采集管线）。
- 网卡变化监听：Linux 可通过 netlink / 定时枚举网卡指纹，macOS/Windows 可按 1s 轮询或系统事件触发立即 `probe` 与 `lan_discover`。

### 4.3 `speaker-config`（向后兼容 `pc.yaml`）

- 默认路径与设备：
  - **Linux**：`$XDG_CONFIG_HOME/turntf-speaker/pc.yaml`（回退 `~/.config/turntf-speaker/pc.yaml`）；状态目录 `$XDG_STATE_HOME/turntf-speaker`；默认虚拟设备 `turntf_speaker`。
  - **Windows**：`%AppData%\turntf-speaker\pc.yaml`；状态目录 `%LocalAppData%\turntf-speaker\state`；默认虚拟设备 `CABLE Input (VB-Audio Virtual Cable)`。
  - **macOS**：`~/.config/turntf-speaker/pc.yaml`；状态目录 `~/.local/state/turntf-speaker`；默认虚拟设备 `BlackHole 2ch`。
- 新增可选字段 `audio.switch_device: bool`（默认 `true`），允许 Windows 用户在未装虚拟声卡时关闭自动切换、直接对指定或当前设备做 WASAPI Loopback。
- `audio.backend` 支持 `auto` / `coreaudio` / `pulse` / `pipewire` / `wasapi` / `ffmpeg`；`media.backend` 支持 `auto` / `media-control` / `applescript` / `mpris` / `smtc` / `none`。

### 4.4 `speaker-audio`（三端音频采集与设备切换）

定义统一异步/回调 Trait：

```rust
#[async_trait]
pub trait DeviceSwitcher: Send + Sync {
    async fn current_output(&self) -> Result<String>;
    async fn list_outputs(&self) -> Result<Vec<String>>;
    async fn set_output(&self, name: &str) -> Result<()>;
    async fn ensure_virtual_device(&self, _name: &str) -> Result<()> { Ok(()) }
    async fn cleanup_virtual_device(&self, _name: &str) -> Result<()> { Ok(()) }
}

#[async_trait]
pub trait CapturePipeline: Send + Sync {
    async fn start(&mut self, spec: CaptureSpec, on_rtp: Arc<dyn Fn(&[u8]) + Send + Sync>) -> Result<()>;
    async fn stop(&mut self) -> Result<()>;
    fn active_backend(&self) -> &'static str;
}
```

#### 各平台实现策略

1. **Linux（当前主力开发验证环境）**
   - **虚拟设备管理**：`PulseDeviceSwitcher`（兼容 PipeWire-Pulse 与 PulseAudio）：
     - 启动前读取当前默认 Sink 并持久化至 `<state_dir>/saved-audio-device.txt`；
     - 若 `turntf_speaker` 不存在，调用 `pactl load-module module-null-sink sink_name=turntf_speaker sink_properties=device.description=Turntf_Speaker`，并将 module ID 写入 `linux-null-sink.id`；
     - 停止或崩溃恢复时恢复原默认 Sink 并卸载 `module-null-sink`——**零外部驱动、本地彻底静音**。
   - **音频采集与编码**：
     - 主路径：使用 `libpulse-binding`（`Simple` 或异步主循环）或 `pipewire-rs` 直读 `turntf_speaker.monitor` `f32le 48kHz stereo` 流，经 `opus` crate 编码并打包为 RFC 3550 RTP 帧，直接调用 `on_rtp` 发送（跳过本地 UDP 环回）；
     - 边缘处理：PipeWire 空 Sink 无音频输出时可能停止推送采样，采集线程需按 `frame_duration_ms` 维持定频输出（不足时填充静音 PCM 送 Opus 编码，确保对端 jitter buffer 时钟连续）；
     - 兜底：保留 `ffmpeg -f pulse -i <sink>.monitor` 子进程模式。

2. **Windows**
   - **虚拟设备与一键自动安装**：
     - 延续“**默认推荐 VB-Cable 自动切设备 + 兼容免驱动 WASAPI Loopback**”策略；
     - 在 `scripts/install-deps.ps1` 及桌面端首次启动引导中，实现全自动幂等安装 VB-Cable（`winget` 优先、官方包提权静默安装 `VBCABLE_Setup_x64.exe -i -h` 兜底），并在安装前后记录/立即恢复用户原默认扬声器与麦克风，彻底消除“装完突然没声音”的认知门槛。
   - **设备切换**：用 `windows` crate 直接调用 COM `IMMDeviceEnumerator` + `IPolicyConfig`（无需第三方工具）。
   - **音频采集**：用 `windows` crate 实现原生 `WASAPICapture`（`IAudioClient` + `IAudioCaptureClient`，支持渲染端点 `AUDCLNT_STREAMFLAGS_LOOPBACK` 与虚拟卡录音端点采集，并内置 `20ms` 静音时钟补偿）+ `opus` 编码直传。

3. **macOS**
   - `SwitchAudioSource`（或 CoreAudio `AudioObjectSetPropertyData` 直接切换默认输出设备，连 `switchaudio-osx` 也可一并省去）+ `BlackHole 2ch`；
   - `coreaudio-rs` / `objc2` 采集 AUHAL 输入 + `opus` 编码直传（未来可扩展 macOS 14.2+ CoreAudio Process Tap 以彻底免除 BlackHole）。

### 4.5 `speaker-media`（三端媒体状态与远控）

统一抽象 `MediaProvider`：

- **Linux（`zbus` MPRIS2）**：
  - 通过 `zbus` 连接 Session D-Bus，扫描 `org.mpris.MediaPlayer2.*` 服务，优先锁定 `PlaybackStatus == "Playing"` 的播放器；
  - 监听 `PropertiesChanged` 与 `Seeked` 信号，实时同步歌曲、状态、进度、`PlaybackRate`；
  - 支持 `mpris:artUrl` 的 `file://` 本地读取和 `http(s)://` 带上限（如 `2 MiB`）+ URL 缓存拉取；
  - 远控映射 `Play` / `Pause` / `PlayPause` / `Next` / `Previous` / `Stop` / `SetPosition`（原生精确 `seek`）。
- **Windows（WinRT SMTC）**：
  - 通过 `windows::Media::Control::GlobalSystemMediaTransportControlsSessionManager` 订阅当前会话与属性/时间线变更，读取 `Thumbnail` 随机流并交由 `image` crate 转码；
  - 无 SMTC 会话时使用 `SendInput` 注入 `VK_MEDIA_*` 按键兜底。
- **macOS**：
  - 兼容调用 `media-control` / AppleScript (`Music`/`Spotify`)，或直接通过 `objc2` 接入系统媒体控制与 `CGEvent` 媒体键。

### 4.6 `speaker-daemon` & 本地 IPC

- 保留 CLI 命令接口与 `Module` 生命周期抽象（`ModuleSnapshot`、`ActionDescriptor` 动态控件、`LogRing`）。
- 本地 IPC 使用 `axum` / `hyper` 暴露原有 `/v1/status`、`/v1/logs`、`/v1/shutdown`、`/v1/modules/{id}/{enable,disable,action}`：
  - **Linux / macOS**：Unix Domain Socket；
  - **Windows**：`tokio::net::windows::named_pipe` 原生 Named Pipe（`\\.\pipe\turntf-speaker`）。

### 4.7 `apps/speaker-desktop`（Tauri v2 统一桌面端）

- 使用 **Tauri v2** + 官方 `tray-icon` 能力，在三端实现统一的无任务栏常驻托盘体验：
  - 左键点击托盘在托盘附近弹出紧凑控制窗（等价现 `NSPopover`）：显示路由状态（`DIRECT`/`RELAY` + RTT）、一键启停、模块快捷开关与动作；
  - 点击“详情与设置”展开完整窗口：实时日志、模块卡片、`pc.yaml` 可视化编辑与连通性测试；
  - 关闭窗口仅隐藏至托盘；点击“退出”时先安全停止 Daemon 并恢复原输出设备再退出。
- **Windows 首启保护**：若检测到 `switch_device = true` 且系统缺少 VB-Cable，弹窗提供“一键安装虚拟声卡”按钮，直接拉起自动安装与原设备还原流程。

---

## 5. Linux 开发机启动检查与分阶段路线

### 5.1 Linux 开发机环境准备（Ubuntu / Debian 示例）

建议在开发机将 `turntf-rs` 与 `turntf-speaker` clone 到同级目录，便于通过 `[patch.crates-io]` 或局部 `path` 依赖联调：

```bash
# 1. 同级拉取两个仓库
mkdir -p ~/dev && cd ~/dev
git clone https://github.com/tursom/turntf-rs.git
git clone https://github.com/tursom/turntf-speaker.git

# 2. 安装 Rust 编译与音视频/桌面系统依赖 (Ubuntu / Debian)
sudo apt update && sudo apt install -y \
  build-essential pkg-config protobuf-compiler \
  libopus-dev libpulse-dev libdbus-1-dev \
  libwebkit2gtk-4.1-dev libayatana-appindicator3-dev librsvg2-dev \
  pulseaudio-utils ffmpeg
```

> 若使用 Arch Linux / Fedora，对应安装 `opus`、`libpulse` / `pipewire-pulse`、`dbus`、`webkit2gtk-4.1`、`libayatana-appindicator`、`protobuf` 即可。

### 5.2 分阶段实施计划与验收标准

#### Phase 1：`turntf-rs` 升级与 `turntf-port-forward-rs` 对齐（在 Linux 上优先完成）
- 盘点现有 `turntf-rs` 代码，对照 `turntf-go v0.1.14` 补齐登录鉴权、多 URL 故障转移、重连游标、`RouteRetry` / `BestEffort` 投递模式与异步 `Handler`；
- 实现 `turntf-port-forward-rs`（`prost` 编译 `tunnel.proto` + `PacketMagic` 分发 + `UdpRelay` 客户端）；
- **验收**：编写单元测试与对拍测试，确认 Rust 客户端能与现有 `turntf` 服务端正常建立 `/ws/realtime` 会话并完成 `tunnel-v1alpha1` UDP 双向收发。

#### Phase 2：`speaker-protocol` / `speaker-config` / `speaker-routing` + Linux Daemon 跑通
- 实现协议层、配置层、路由状态机与守护进程框架；
- 移植现有 Go 仓库中 `routing`、`signaling`、`media/protocol`、`config` 的全部单元测试用例到 Rust `cargo test`；
- 实现 Linux 音频（`PulseDeviceSwitcher` + `module-null-sink` + Opus RTP 直传）与 Linux 媒体（`zbus` MPRIS2）；
- **验收**：在 Linux 桌面实测手机端播放 PC 音频、本地自动静音、切歌/进度条 `seek`/封面同步、`RELAY <-> DIRECT` 自动切换、异常 `kill -9` 重启自动清理残留 `null-sink` 并恢复扬声器。

#### Phase 3：Windows 原生后端与一键脚本
- 实现 `WindowsDeviceSwitcher`（COM `IPolicyConfig`）、`WASAPICapture`（Loopback + 静音时钟补偿）、WinRT `SMTC` + `SendInput` 兜底与 Named Pipe IPC；
- 完成 `scripts/install-deps.ps1`（VB-Cable 静默自动安装 + 安装后立即恢复原默认设备）；
- **验收**：在 Linux 上配置交叉编译检查通过（`x86_64-pc-windows-msvc` / `gnu`），并在 Windows 实机验证“VB-Cable 自动切换静音”和“`switch_device: false` 免驱动 Loopback”两种模式。

#### Phase 4：Tauri v2 桌面端（`speaker-desktop`）与 macOS 后端
- 完成 `ui-web` 与 Tauri v2 系统托盘/弹窗/设置/VB-Cable 引导界面；
- 补齐 macOS 音频与媒体后端（在此之前 macOS 可继续使用现有 Go + SwiftUI 发布版无缝过渡）；
- 配置 GitHub Actions 三平台自动化构建与发布流水线（`.deb`/`.AppImage`、`.msi`/`.exe`、`.dmg`）。
