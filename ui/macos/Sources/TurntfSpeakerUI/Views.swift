import SwiftUI

struct PopoverContentView: View {
    @ObservedObject var controller: DaemonController
    let onOpenDetailWindow: (PanelTab) -> Void
    let onQuit: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            headerSection

            Divider()

            if !controller.configExists {
                missingConfigBanner
            }

            if let err = controller.errorMessage, !err.isEmpty {
                HStack(alignment: .top, spacing: 6) {
                    Image(systemName: "exclamationmark.triangle.fill")
                        .foregroundColor(.orange)
                    Text(err)
                        .font(.caption)
                        .foregroundColor(.primary)
                        .fixedSize(horizontal: false, vertical: true)
                }
                .padding(8)
                .background(Color.orange.opacity(0.12))
                .cornerRadius(8)
            }

            if let snap = controller.snapshot, snap.running {
                turntfCard(snap.turntf)

                ScrollView {
                    VStack(spacing: 10) {
                        ForEach(snap.modules) { mod in
                            ModuleCardView(mod: mod, controller: controller)
                        }

                        if controller.showLogs, let logs = snap.logs, !logs.isEmpty {
                            logsBox(logs)
                        }
                    }
                }
                .frame(maxHeight: 330)
            } else {
                stoppedPlaceholder
            }

            Divider()

            footerBar
        }
        .padding(14)
        .frame(width: 400)
    }

    private var headerSection: some View {
        HStack {
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 6) {
                    Circle()
                        .fill(controller.snapshot?.running == true ? Color.green : Color.secondary.opacity(0.5))
                        .frame(width: 8, height: 8)
                    Text("Turntf Speaker")
                        .font(.headline)
                }
                if let snap = controller.snapshot, snap.running {
                    Text("PID \(snap.pid) • Uptime \(snap.uptimeSec)s")
                        .font(.caption)
                        .foregroundColor(.secondary)
                } else {
                    Text("Idle • Local Mac Audio")
                        .font(.caption)
                        .foregroundColor(.secondary)
                }
            }

            Spacer()

            Button(action: {
                Task { await controller.toggleDaemon() }
            }) {
                HStack(spacing: 5) {
                    if controller.isBusy {
                        ProgressView().controlSize(.small)
                    } else {
                        Image(systemName: controller.snapshot?.running == true ? "stop.fill" : "play.fill")
                    }
                    Text(controller.snapshot?.running == true ? "Stop" : "Start")
                }
                .frame(minWidth: 72)
            }
            .buttonStyle(.borderedProminent)
            .tint(controller.snapshot?.running == true ? .red : .accentColor)
            .disabled(controller.isBusy)
        }
    }

    private var missingConfigBanner: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text("Config not found:")
                .font(.caption.bold())
            Text(controller.configPath)
                .font(.caption2.monospaced())
                .foregroundColor(.secondary)
                .lineLimit(2)
            HStack {
                Button("Create & Edit Config") {
                    Task { await controller.initConfigIfNeededAndOpen() }
                }
                .controlSize(.small)
                Button("Choose File...") {
                    controller.pickConfigFile()
                }
                .controlSize(.small)
            }
        }
        .padding(10)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color.blue.opacity(0.08))
        .cornerRadius(8)
    }

    private func turntfCard(_ status: TurntfStatus) -> some View {
        HStack {
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 6) {
                    Text("turntf /ws/realtime")
                        .font(.caption.bold())
                    Text(status.connected ? "Connected" : "Reconnecting")
                        .font(.caption2.bold())
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background((status.connected ? Color.green : Color.orange).opacity(0.18))
                        .foregroundColor(status.connected ? .green : .orange)
                        .cornerRadius(4)
                }
                Text("Peer \(status.peerNodeID):\(status.peerUserID) • rule: \(status.peerRule)")
                    .font(.caption2)
                    .foregroundColor(.secondary)
                if !status.baseURL.isEmpty {
                    let clusterSuffix = (status.baseURLs?.count ?? 0) > 1 ? " (\(status.baseURLs!.count) nodes)" : ""
                    Text("\(status.baseURL)\(clusterSuffix)")
                        .font(.caption2)
                        .foregroundColor(.secondary)
                        .lineLimit(1)
                        .truncationMode(.middle)
                }
                if let err = status.lastError, !err.isEmpty, !status.connected {
                    Text(err)
                        .font(.caption2)
                        .foregroundColor(.orange)
                        .lineLimit(3)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            Spacer()
        }
        .padding(8)
        .background(Color(nsColor: .controlBackgroundColor))
        .cornerRadius(8)
    }

    private var stoppedPlaceholder: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("Click Start to route macOS system audio to your phone via LAN Direct or turntf Relay.")
                .font(.caption)
                .foregroundColor(.secondary)
            if let doc = controller.doctorOutput {
                Text(doc)
                    .font(.caption2.monospaced())
                    .padding(8)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color(nsColor: .textBackgroundColor))
                    .cornerRadius(6)
            }
        }
        .padding(.vertical, 4)
    }

    private func logsBox(_ logs: [LogEntry]) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("Recent Logs")
                .font(.caption.bold())
                .foregroundColor(.secondary)
            VStack(alignment: .leading, spacing: 2) {
                ForEach(logs.suffix(12)) { entry in
                    Text(entry.message)
                        .font(.system(size: 10, design: .monospaced))
                        .foregroundColor(.secondary)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
            }
            .padding(8)
            .background(Color(nsColor: .textBackgroundColor))
            .cornerRadius(6)
        }
    }

    private var footerBar: some View {
        HStack(spacing: 8) {
            Button("Settings") {
                onOpenDetailWindow(.settings)
            }
            .buttonStyle(.link)
            .font(.caption)

            Button("Doctor") {
                Task { await controller.runDoctor() }
            }
            .buttonStyle(.link)
            .font(.caption)

            if controller.snapshot?.running == true {
                Button(controller.showLogs ? "Hide Logs" : "Logs") {
                    controller.showLogs.toggle()
                }
                .buttonStyle(.link)
                .font(.caption)
            }

            Spacer()

            Button("Panel") {
                onOpenDetailWindow(.status)
            }
            .controlSize(.small)

            Button("Quit") {
                onQuit()
            }
            .controlSize(.small)
        }
    }
}

struct ModuleCardView: View {
    let mod: ModuleSnapshot
    @ObservedObject var controller: DaemonController

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                VStack(alignment: .leading, spacing: 2) {
                    Text(mod.displayName)
                        .font(.subheadline.bold())
                    Text(mod.summary)
                        .font(.caption)
                        .foregroundColor(.secondary)
                }
                Spacer()
                Toggle("", isOn: Binding(
                    get: { mod.enabled },
                    set: { nextVal in
                        Task { await controller.setModuleEnabled(id: mod.id, enabled: nextVal) }
                    }
                ))
                .labelsHidden()
                .toggleStyle(.switch)
                .controlSize(.small)
            }

            if let err = mod.lastError, !err.isEmpty {
                Text(err)
                    .font(.caption2)
                    .foregroundColor(.red)
            }

            if let details = mod.audioDetails {
                audioDetailsView(details)
            }

            if let media = mod.mediaDetails {
                mediaDetailsView(media)
            }

            if let actions = mod.actions, !actions.isEmpty {
                actionsBar(actions)
            }
        }
        .padding(10)
        .background(Color(nsColor: .controlBackgroundColor))
        .cornerRadius(10)
    }

    private func audioDetailsView(_ details: AudioModuleDetails) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 8) {
                routeBadge(details.router.mode)
                Text(details.router.target)
                    .font(.caption.monospaced())
                    .lineLimit(1)
                Spacer()
                if let rtt = details.router.lastRTTMs {
                    Text("\(rtt) ms")
                        .font(.caption.bold().monospacedDigit())
                        .foregroundColor(.green)
                }
            }

            HStack {
                Label("Direct: \(details.router.directPackets)", systemImage: "wifi")
                Spacer()
                Label("Relay: \(details.router.relayPackets)", systemImage: "cloud")
                Spacer()
                if let backend = details.backend, !backend.isEmpty {
                    Text("\(backend) • \(details.bitrate)")
                } else {
                    Text(details.bitrate)
                }
            }
            .font(.caption2)
            .foregroundColor(.secondary)

            if let prev = details.previousDevice, !prev.isEmpty {
                Text("Output: \(details.virtualDevice) (restores → \(prev))")
                    .font(.caption2)
                    .foregroundColor(.secondary)
                    .lineLimit(1)
            }

            if let cands = details.router.candidates, !cands.isEmpty {
                VStack(alignment: .leading, spacing: 3) {
                    ForEach(cands) { cand in
                        HStack {
                            Text(cand.ip)
                                .font(.caption2.monospaced())
                            Text("(\(cand.source))")
                                .font(.caption2)
                                .foregroundColor(.secondary)
                            Spacer()
                            if let rtt = cand.lastRTTMs {
                                Text("\(rtt) ms")
                                    .font(.caption2.monospacedDigit())
                                    .foregroundColor(rtt < 80 ? .green : .orange)
                            } else if let err = cand.lastError, !err.isEmpty {
                                let isBlocked = err.contains("broken pipe") || err.contains("operation not permitted")
                                Text(isBlocked ? "local net blocked" : "timeout")
                                    .font(.caption2)
                                    .foregroundColor(isBlocked ? .orange : .secondary)
                                    .help(err)
                            }
                        }
                    }
                }
                .padding(6)
                .background(Color(nsColor: .textBackgroundColor).opacity(0.6))
                .cornerRadius(6)
            }
        }
    }

    private func mediaDetailsView(_ details: MediaModuleDetails) -> some View {
        let st = details.state
        return VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 8) {
                playbackBadge(st.active ? st.playbackState : "stopped")
                if !st.app.isEmpty {
                    Text(st.app)
                        .font(.caption.bold())
                        .foregroundColor(.secondary)
                }
                Spacer()
                if !details.activeBackend.isEmpty {
                    Text(details.activeBackend)
                        .font(.caption2.monospaced())
                        .foregroundColor(.secondary)
                }
            }

            if st.active && !st.title.isEmpty {
                Text(st.title)
                    .font(.caption.bold())
                    .lineLimit(1)
                let subtitle = [st.artist, st.album].filter { !$0.isEmpty }.joined(separator: " • ")
                if !subtitle.isEmpty {
                    Text(subtitle)
                        .font(.caption2)
                        .foregroundColor(.secondary)
                        .lineLimit(1)
                }
                if st.durationMs > 0 {
                    if st.active && st.playbackState == "playing" {
                        TimelineView(.periodic(from: .now, by: 0.5)) { context in
                            mediaProgressRow(st: st, positionMs: st.extrapolatedPositionMs(at: context.date))
                        }
                    } else {
                        mediaProgressRow(st: st, positionMs: st.extrapolatedPositionMs(at: Date()))
                    }
                }
            } else {
                Text("No active media playback")
                    .font(.caption2)
                    .foregroundColor(.secondary)
            }

            HStack {
                Text("Synced: \(details.statesSent)")
                Spacer()
                Text("Cmds: \(details.commandsExecuted)")
            }
            .font(.caption2)
            .foregroundColor(.secondary)
        }
    }

    private func mediaProgressRow(st: AudioMediaStateSnapshot, positionMs: Int64) -> some View {
        HStack {
            Text(formatDuration(positionMs))
            ProgressView(value: min(1.0, max(0.0, Double(positionMs) / Double(st.durationMs))))
                .progressViewStyle(.linear)
            Text(formatDuration(st.durationMs))
        }
        .font(.caption2.monospacedDigit())
        .foregroundColor(.secondary)
    }

    private func actionsBar(_ actions: [ActionDescriptor]) -> some View {
        let choiceActions = actions.filter { $0.kind == "choice" && !($0.options ?? []).isEmpty }
        let buttonActions = actions.filter { $0.kind != "choice" }
        return VStack(alignment: .leading, spacing: 6) {
            ForEach(choiceActions) { act in
                let options = act.options ?? []
                Picker(act.label, selection: Binding(
                    get: { act.current ?? options[0] },
                    set: { selected in
                        let paramKey = act.param ?? "value"
                        Task {
                            await controller.runAction(
                                moduleID: mod.id,
                                action: act.id,
                                params: [paramKey: selected]
                            )
                        }
                    }
                )) {
                    ForEach(options, id: \.self) { opt in
                        Text(formatOption(opt)).tag(opt)
                    }
                }
                .pickerStyle(.segmented)
                .controlSize(.small)
            }
            if !buttonActions.isEmpty {
                HStack(spacing: 6) {
                    ForEach(buttonActions) { act in
                        Button(act.label) {
                            Task { await controller.runAction(moduleID: mod.id, action: act.id) }
                        }
                        .controlSize(.small)
                    }
                }
            }
        }
    }

    private func playbackBadge(_ state: String) -> some View {
        let color: Color
        switch state {
        case "playing": color = .green
        case "paused": color = .orange
        default: color = .secondary
        }
        return Text(state.uppercased())
            .font(.caption2.bold())
            .padding(.horizontal, 6)
            .padding(.vertical, 2)
            .background(color.opacity(0.18))
            .foregroundColor(color)
            .cornerRadius(4)
    }

    private func formatDuration(_ ms: Int64) -> String {
        let totalSec = max(0, Int(ms / 1000))
        let mins = totalSec / 60
        let secs = totalSec % 60
        return String(format: "%d:%02d", mins, secs)
    }

    private func routeBadge(_ mode: String) -> some View {
        let isDirect = mode == "DIRECT"
        return Text(mode)
            .font(.caption2.bold())
            .padding(.horizontal, 6)
            .padding(.vertical, 2)
            .background((isDirect ? Color.green : Color.blue).opacity(0.2))
            .foregroundColor(isDirect ? .green : .blue)
            .cornerRadius(4)
    }

    private func formatOption(_ opt: String) -> String {
        switch opt {
        case "auto": return "Auto"
        case "force_direct": return "Direct"
        case "force_relay": return "Relay"
        default: return opt
        }
    }
}

struct DetailWindowView: View {
    @ObservedObject var controller: DaemonController

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack {
                VStack(alignment: .leading, spacing: 4) {
                    Text("Turntf Speaker Control Panel")
                        .font(.title2.bold())
                    Text("Config: \(controller.configPath)")
                        .font(.caption.monospaced())
                        .foregroundColor(.secondary)
                }
                Spacer()
                Picker("", selection: $controller.selectedTab) {
                    ForEach(PanelTab.allCases, id: \.self) { tab in
                        Text(tab.rawValue).tag(tab)
                    }
                }
                .pickerStyle(.segmented)
                .frame(width: 240)

                Button("Choose Config...") {
                    controller.pickConfigFile()
                }
                Button(controller.snapshot?.running == true ? "Stop Daemon" : "Start Daemon") {
                    Task { await controller.toggleDaemon() }
                }
                .buttonStyle(.borderedProminent)
                .tint(controller.snapshot?.running == true ? .red : .accentColor)
                .disabled(controller.isBusy)
            }

            Divider()

            if controller.selectedTab == .settings {
                SettingsAndTestView(controller: controller)
            } else {
                statusAndLogsTab
            }
        }
        .padding(18)
        .frame(minWidth: 780, minHeight: 540)
        .onAppear {
            if controller.draftConfig == nil {
                Task { await controller.loadConfig() }
            }
        }
    }

    @ViewBuilder
    private var statusAndLogsTab: some View {
        if let snap = controller.snapshot, snap.running {
            HStack(alignment: .top, spacing: 14) {
                ScrollView {
                    VStack(spacing: 12) {
                        ForEach(snap.modules) { mod in
                            ModuleCardView(mod: mod, controller: controller)
                        }
                    }
                }
                .frame(minWidth: 340)

                VStack(alignment: .leading, spacing: 6) {
                    Text("Live Daemon Logs")
                        .font(.headline)
                    ScrollView {
                        LazyVStack(alignment: .leading, spacing: 3) {
                            ForEach(snap.logs ?? []) { entry in
                                Text("\(entry.timestamp)  \(entry.message)")
                                    .font(.system(size: 11, design: .monospaced))
                                    .textSelection(.enabled)
                            }
                        }
                        .padding(8)
                    }
                    .background(Color(nsColor: .textBackgroundColor))
                    .cornerRadius(8)
                }
                .frame(minWidth: 340)
            }
        } else {
            VStack(alignment: .leading, spacing: 10) {
                Text("Daemon is currently stopped.")
                    .font(.headline)
                HStack {
                    Button("Run Environment Check (Doctor)") {
                        Task { await controller.runDoctor() }
                    }
                    Button(controller.isTestingConnectivity ? "Testing..." : "Test Connectivity") {
                        Task { await controller.testConnectivity() }
                    }
                    .disabled(controller.isTestingConnectivity)
                    Button("Edit Settings in UI") {
                        controller.selectedTab = .settings
                        Task { await controller.loadConfig() }
                    }
                }
                if let report = controller.connectivityReport {
                    ConnectivityReportCard(report: report)
                }
                if let doc = controller.doctorOutput {
                    Text(doc)
                        .font(.system(size: 12, design: .monospaced))
                        .padding(10)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .background(Color(nsColor: .textBackgroundColor))
                        .cornerRadius(8)
                }
            }
            Spacer()
        }
    }
}

struct SettingsAndTestView: View {
    @ObservedObject var controller: DaemonController

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if let err = controller.configLoadError, !err.isEmpty {
                HStack(spacing: 8) {
                    Image(systemName: "exclamationmark.triangle.fill")
                        .foregroundColor(.orange)
                    Text(err)
                        .font(.caption)
                        .textSelection(.enabled)
                    Spacer()
                }
                .padding(8)
                .background(Color.orange.opacity(0.12))
                .cornerRadius(8)
            }

            if let banner = controller.configSaveBanner, !banner.isEmpty {
                HStack(spacing: 8) {
                    Image(systemName: "checkmark.circle.fill")
                        .foregroundColor(.green)
                    Text(banner)
                        .font(.caption)
                    Spacer()
                }
                .padding(8)
                .background(Color.green.opacity(0.12))
                .cornerRadius(8)
            }

            if let draft = Binding($controller.draftConfig) {
                ScrollView {
                    VStack(alignment: .leading, spacing: 14) {
                        turntfSection(draft)
                        peerSection(draft)
                        HStack(alignment: .top, spacing: 14) {
                            audioSection(draft)
                            mediaSection(draft)
                        }
                        probeAndDaemonSection(draft)

                        if let report = controller.connectivityReport {
                            ConnectivityReportCard(report: report)
                        }
                    }
                    .padding(.bottom, 6)
                }
            } else {
                VStack(spacing: 10) {
                    ProgressView("Loading configuration...")
                    Button("Reload") {
                        Task { await controller.loadConfig() }
                    }
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
            }

            Divider()

            HStack(spacing: 10) {
                Button("Reload") {
                    Task { await controller.loadConfig() }
                }
                Button("Open YAML File") {
                    Task { await controller.initConfigIfNeededAndOpen() }
                }

                Spacer()

                Button {
                    Task { await controller.testConnectivity() }
                } label: {
                    HStack(spacing: 5) {
                        if controller.isTestingConnectivity {
                            ProgressView().controlSize(.small)
                        }
                        Text(controller.isTestingConnectivity ? "Testing..." : "Test Connectivity")
                    }
                }
                .disabled(controller.draftConfig == nil || controller.isTestingConnectivity)

                Button("Save") {
                    Task { await controller.saveConfig(restartIfRunning: false) }
                }
                .buttonStyle(.borderedProminent)
                .disabled(controller.draftConfig == nil || controller.isSavingConfig)

                if controller.snapshot?.running == true {
                    Button("Save & Restart") {
                        Task { await controller.saveConfig(restartIfRunning: true) }
                    }
                    .buttonStyle(.borderedProminent)
                    .tint(.orange)
                    .disabled(controller.draftConfig == nil || controller.isSavingConfig || controller.isBusy)
                }
            }
        }
    }

    private func turntfSection(_ cfg: Binding<EditableConfig>) -> some View {
        GroupBox("Turntf Cluster & Credentials") {
            VStack(alignment: .leading, spacing: 10) {
                HStack {
                    Text("Cluster Base URLs (base_url)")
                        .font(.caption.bold())
                    Spacer()
                    Button("+ Add URL") {
                        cfg.turntf.baseURLs.wrappedValue.append("https://")
                    }
                    .controlSize(.small)
                }

                ForEach(cfg.turntf.baseURLs.wrappedValue.indices, id: \.self) { idx in
                    HStack(spacing: 8) {
                        TextField("https://turntf.example.com", text: Binding(
                            get: { cfg.turntf.baseURLs.wrappedValue[idx] },
                            set: { cfg.turntf.baseURLs.wrappedValue[idx] = $0 }
                        ))
                        .textFieldStyle(.roundedBorder)
                        .font(.caption.monospaced())

                        if let ep = endpointResult(for: cfg.turntf.baseURLs.wrappedValue[idx]) {
                            endpointBadge(ep)
                        }

                        Button(role: .destructive) {
                            cfg.turntf.baseURLs.wrappedValue.remove(at: idx)
                        } label: {
                            Image(systemName: "minus.circle")
                        }
                        .buttonStyle(.borderless)
                        .disabled(cfg.turntf.baseURLs.wrappedValue.count <= 1)
                    }
                }

                Divider()

                HStack(spacing: 12) {
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Login Name").font(.caption2).foregroundColor(.secondary)
                        TextField("mac-speaker-client", text: optionalStringBinding(cfg.turntf.credentials.loginName))
                            .textFieldStyle(.roundedBorder)
                    }

                    VStack(alignment: .leading, spacing: 4) {
                        Text("Node ID (optional)").font(.caption2).foregroundColor(.secondary)
                        TextField("0", text: optionalInt64Binding(cfg.turntf.credentials.nodeID))
                            .textFieldStyle(.roundedBorder)
                    }
                    .frame(width: 150)

                    VStack(alignment: .leading, spacing: 4) {
                        Text("User ID (optional)").font(.caption2).foregroundColor(.secondary)
                        TextField("0", text: optionalInt64Binding(cfg.turntf.credentials.userID))
                            .textFieldStyle(.roundedBorder)
                    }
                    .frame(width: 150)
                }

                HStack(spacing: 12) {
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Password").font(.caption2).foregroundColor(.secondary)
                        HStack(spacing: 6) {
                            if controller.showPassword {
                                TextField("password", text: cfg.turntf.credentials.password.value)
                                    .textFieldStyle(.roundedBorder)
                            } else {
                                SecureField("password", text: cfg.turntf.credentials.password.value)
                                    .textFieldStyle(.roundedBorder)
                            }
                            Button {
                                controller.showPassword.toggle()
                            } label: {
                                Image(systemName: controller.showPassword ? "eye.slash" : "eye")
                            }
                            .buttonStyle(.borderless)
                        }
                    }

                    VStack(alignment: .leading, spacing: 4) {
                        Text("Password Source").font(.caption2).foregroundColor(.secondary)
                        Picker("", selection: cfg.turntf.credentials.password.source) {
                            Text("plain").tag("plain")
                            Text("hashed").tag("hashed")
                        }
                        .labelsHidden()
                        .frame(width: 100)
                    }

                    VStack(alignment: .leading, spacing: 4) {
                        Text("Request Timeout").font(.caption2).foregroundColor(.secondary)
                        TextField("10s", text: optionalStringBinding(cfg.turntf.requestTimeout, defaultVal: "10s"))
                            .textFieldStyle(.roundedBorder)
                    }
                    .frame(width: 110)

                    VStack(alignment: .leading, spacing: 4) {
                        Text("Ping Interval").font(.caption2).foregroundColor(.secondary)
                        TextField("30s", text: optionalStringBinding(cfg.turntf.pingInterval, defaultVal: "30s"))
                            .textFieldStyle(.roundedBorder)
                    }
                    .frame(width: 110)
                }
            }
            .padding(8)
        }
    }

    private func peerSection(_ cfg: Binding<EditableConfig>) -> some View {
        GroupBox("Peer (Phone Target)") {
            HStack(spacing: 12) {
                VStack(alignment: .leading, spacing: 4) {
                    Text("Server Node ID").font(.caption2).foregroundColor(.secondary)
                    TextField("4096", value: cfg.peer.serverUser.nodeID, format: .number.grouping(.never))
                        .textFieldStyle(.roundedBorder)
                }
                VStack(alignment: .leading, spacing: 4) {
                    Text("Server User ID").font(.caption2).foregroundColor(.secondary)
                    TextField("1036", value: cfg.peer.serverUser.userID, format: .number.grouping(.never))
                        .textFieldStyle(.roundedBorder)
                }
                VStack(alignment: .leading, spacing: 4) {
                    Text("Remote Rule").font(.caption2).foregroundColor(.secondary)
                    TextField("audio", text: cfg.peer.remoteRule)
                        .textFieldStyle(.roundedBorder)
                }
                .frame(width: 110)
                VStack(alignment: .leading, spacing: 4) {
                    Text("Handshake").font(.caption2).foregroundColor(.secondary)
                    TextField("10s", text: optionalStringBinding(cfg.peer.handshakeTimeout, defaultVal: "10s"))
                        .textFieldStyle(.roundedBorder)
                }
                .frame(width: 90)
                VStack(alignment: .leading, spacing: 4) {
                    Text("UDP Idle").font(.caption2).foregroundColor(.secondary)
                    TextField("2m0s", text: optionalStringBinding(cfg.peer.udpIdleTimeout, defaultVal: "2m0s"))
                        .textFieldStyle(.roundedBorder)
                }
                .frame(width: 90)
            }
            .padding(8)
        }
    }

    private func audioSection(_ cfg: Binding<EditableConfig>) -> some View {
        GroupBox("Audio Capture") {
            VStack(alignment: .leading, spacing: 8) {
                Toggle("Enable System Audio Stream", isOn: optionalBoolBinding(cfg.audio.enabled, defaultVal: true))
                VStack(alignment: .leading, spacing: 4) {
                    Text("Capture Backend").font(.caption2).foregroundColor(.secondary)
                    Picker("", selection: optionalStringBinding(cfg.audio.backend, defaultVal: "auto")) {
                        Text("auto").tag("auto")
                        Text("coreaudio").tag("coreaudio")
                        Text("ffmpeg").tag("ffmpeg")
                    }
                    .labelsHidden()
                    .pickerStyle(.segmented)
                }
                HStack(spacing: 8) {
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Device").font(.caption2).foregroundColor(.secondary)
                        TextField("BlackHole 2ch", text: cfg.audio.device)
                            .textFieldStyle(.roundedBorder)
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Bitrate").font(.caption2).foregroundColor(.secondary)
                        TextField("96k", text: cfg.audio.bitrate)
                            .textFieldStyle(.roundedBorder)
                    }
                    .frame(width: 72)
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Frame ms").font(.caption2).foregroundColor(.secondary)
                        Picker("", selection: optionalIntBinding(cfg.audio.frameDurationMs, defaultVal: 20)) {
                            Text("10").tag(10)
                            Text("20").tag(20)
                        }
                        .labelsHidden()
                        .frame(width: 64)
                    }
                }
                HStack(spacing: 8) {
                    VStack(alignment: .leading, spacing: 4) {
                        Text("RTP Port").font(.caption2).foregroundColor(.secondary)
                        TextField("15000", value: cfg.audio.localRTPPort, format: .number.grouping(.never))
                            .textFieldStyle(.roundedBorder)
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        Text("RTCP Port").font(.caption2).foregroundColor(.secondary)
                        TextField("15001", value: cfg.audio.localRTCPPort, format: .number.grouping(.never))
                            .textFieldStyle(.roundedBorder)
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Relay Port").font(.caption2).foregroundColor(.secondary)
                        TextField("15002", value: cfg.audio.relayUDPPort, format: .number.grouping(.never))
                            .textFieldStyle(.roundedBorder)
                    }
                }
            }
            .padding(8)
        }
    }

    private func mediaSection(_ cfg: Binding<EditableConfig>) -> some View {
        GroupBox("Media Control") {
            VStack(alignment: .leading, spacing: 8) {
                Toggle("Enable Now Playing & Remote Control", isOn: optionalBoolBinding(cfg.media.enabled, defaultVal: true))
                VStack(alignment: .leading, spacing: 4) {
                    Text("Backend").font(.caption2).foregroundColor(.secondary)
                    Picker("", selection: optionalStringBinding(cfg.media.backend, defaultVal: "auto")) {
                        Text("auto").tag("auto")
                        Text("media-control").tag("media-control")
                        Text("applescript").tag("applescript")
                    }
                    .labelsHidden()
                    .pickerStyle(.segmented)
                }
                VStack(alignment: .leading, spacing: 4) {
                    Text("Poll Interval (fallback)").font(.caption2).foregroundColor(.secondary)
                    TextField("2s", text: optionalStringBinding(cfg.media.pollInterval, defaultVal: "2s"))
                        .textFieldStyle(.roundedBorder)
                }
            }
            .padding(8)
        }
    }

    private func probeAndDaemonSection(_ cfg: Binding<EditableConfig>) -> some View {
        GroupBox("LAN Probe & Daemon") {
            VStack(alignment: .leading, spacing: 8) {
                HStack(spacing: 10) {
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Interval").font(.caption2).foregroundColor(.secondary)
                        TextField("2s", text: cfg.probe.interval).textFieldStyle(.roundedBorder)
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Timeout").font(.caption2).foregroundColor(.secondary)
                        TextField("300ms", text: cfg.probe.timeout).textFieldStyle(.roundedBorder)
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Direct RTT").font(.caption2).foregroundColor(.secondary)
                        TextField("80ms", text: cfg.probe.directThresholdRTT).textFieldStyle(.roundedBorder)
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Up Count").font(.caption2).foregroundColor(.secondary)
                        TextField("2", value: cfg.probe.upSuccessCount, format: .number.grouping(.never))
                            .textFieldStyle(.roundedBorder)
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Down Count").font(.caption2).foregroundColor(.secondary)
                        TextField("3", value: cfg.probe.downFailCount, format: .number.grouping(.never))
                            .textFieldStyle(.roundedBorder)
                    }
                }

                HStack(spacing: 10) {
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Fallback LAN IPs (comma-separated)").font(.caption2).foregroundColor(.secondary)
                        TextField("192.168.1.50, 192.168.1.99", text: Binding(
                            get: { cfg.probe.fallbackLANIPs.wrappedValue.joined(separator: ", ") },
                            set: { raw in
                                cfg.probe.fallbackLANIPs.wrappedValue = raw
                                    .split(separator: ",")
                                    .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                                    .filter { !$0.isEmpty }
                            }
                        ))
                        .textFieldStyle(.roundedBorder)
                        .font(.caption.monospaced())
                    }

                    VStack(alignment: .leading, spacing: 4) {
                        Text("State Dir").font(.caption2).foregroundColor(.secondary)
                        TextField("~/.local/state/turntf-speaker", text: optionalStringBinding(cfg.daemon.stateDir))
                            .textFieldStyle(.roundedBorder)
                            .font(.caption.monospaced())
                    }
                }
            }
            .padding(8)
        }
    }

    private func endpointResult(for rawURL: String) -> EndpointTestResult? {
        let normalized = rawURL.trimmingCharacters(in: .whitespacesAndNewlines).trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        return controller.connectivityReport?.endpoints.first { $0.url == normalized }
    }

    @ViewBuilder
    private func endpointBadge(_ ep: EndpointTestResult) -> some View {
        if ep.ok {
            Text("OK \(ep.latencyMs)ms")
                .font(.caption2.bold().monospacedDigit())
                .padding(.horizontal, 6)
                .padding(.vertical, 2)
                .background(Color.green.opacity(0.18))
                .foregroundColor(.green)
                .cornerRadius(4)
        } else {
            Text(ep.status)
                .font(.caption2.bold())
                .padding(.horizontal, 6)
                .padding(.vertical, 2)
                .background(Color.orange.opacity(0.18))
                .foregroundColor(.orange)
                .cornerRadius(4)
                .help(ep.error ?? ep.status)
        }
    }

    private func optionalStringBinding(_ source: Binding<String?>, defaultVal: String = "") -> Binding<String> {
        Binding(
            get: { source.wrappedValue ?? defaultVal },
            set: { source.wrappedValue = $0 }
        )
    }

    private func optionalBoolBinding(_ source: Binding<Bool?>, defaultVal: Bool = true) -> Binding<Bool> {
        Binding(
            get: { source.wrappedValue ?? defaultVal },
            set: { source.wrappedValue = $0 }
        )
    }

    private func optionalIntBinding(_ source: Binding<Int?>, defaultVal: Int) -> Binding<Int> {
        Binding(
            get: { source.wrappedValue ?? defaultVal },
            set: { source.wrappedValue = $0 }
        )
    }

    private func optionalInt64Binding(_ source: Binding<Int64?>) -> Binding<String> {
        Binding(
            get: {
                if let v = source.wrappedValue, v != 0 { return String(v) }
                return ""
            },
            set: { raw in
                let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
                source.wrappedValue = trimmed.isEmpty ? nil : Int64(trimmed)
            }
        )
    }
}

struct ConnectivityReportCard: View {
    let report: ConnectivityReport

    var body: some View {
        GroupBox("Connectivity Test Result") {
            VStack(alignment: .leading, spacing: 6) {
                HStack(spacing: 8) {
                    Image(systemName: report.ok ? "checkmark.circle.fill" : "xmark.octagon.fill")
                        .foregroundColor(report.ok ? .green : .red)
                    Text(report.summary)
                        .font(.caption.bold())
                    Spacer()
                }

                ForEach(report.endpoints) { ep in
                    VStack(alignment: .leading, spacing: 2) {
                        HStack(spacing: 8) {
                            Text(ep.ok ? "OK" : ep.status.uppercased())
                                .font(.caption2.bold())
                                .padding(.horizontal, 6)
                                .padding(.vertical, 2)
                                .background((ep.ok ? Color.green : Color.orange).opacity(0.18))
                                .foregroundColor(ep.ok ? .green : .orange)
                                .cornerRadius(4)
                            Text(ep.url)
                                .font(.caption.monospaced())
                                .lineLimit(1)
                            Spacer()
                            Text("\(ep.latencyMs) ms")
                                .font(.caption2.monospacedDigit())
                                .foregroundColor(.secondary)
                        }
                        if ep.ok, let nodeID = ep.servingNodeID {
                            Text("serving_node=\(nodeID) • user=\(ep.userNodeID ?? 0):\(ep.userID ?? 0)")
                                .font(.caption2.monospaced())
                                .foregroundColor(.secondary)
                        } else if let err = ep.error, !err.isEmpty {
                            Text(err)
                                .font(.caption2)
                                .foregroundColor(.orange)
                                .textSelection(.enabled)
                        }
                    }
                    .padding(6)
                    .background(Color(nsColor: .textBackgroundColor).opacity(0.6))
                    .cornerRadius(6)
                }

                if let lans = report.lanProbes, !lans.isEmpty {
                    Divider()
                    ForEach(lans) { lan in
                        HStack {
                            Text("LAN \(lan.ip):\(lan.port)")
                                .font(.caption2.monospaced())
                            Spacer()
                            if lan.ok, let ms = lan.latencyMs {
                                Text("\(ms) ms")
                                    .font(.caption2.bold().monospacedDigit())
                                    .foregroundColor(.green)
                            } else {
                                Text(lan.error ?? "timeout")
                                    .font(.caption2)
                                    .foregroundColor(.secondary)
                            }
                        }
                    }
                }
            }
            .padding(6)
        }
    }
}
