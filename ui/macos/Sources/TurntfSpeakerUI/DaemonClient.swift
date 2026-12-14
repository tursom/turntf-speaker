import AppKit
import Darwin
import Foundation
import Network

enum PanelTab: String, CaseIterable {
    case status = "Status & Logs"
    case settings = "Settings & Test"
}

@MainActor
final class DaemonController: ObservableObject {
    @Published var snapshot: DaemonSnapshot?
    @Published var configPath: String
    @Published var socketPath: String
    @Published var isBusy: Bool = false
    @Published var errorMessage: String?
    @Published var doctorOutput: String?
    @Published var configExists: Bool = false
    @Published var showLogs: Bool = false
    @Published var selectedTab: PanelTab = .status
    @Published var configDoc: ConfigDocument?
    @Published var draftConfig: EditableConfig?
    @Published var configLoadError: String?
    @Published var configSaveBanner: String?
    @Published var isSavingConfig: Bool = false
    @Published var isTestingConnectivity: Bool = false
    @Published var connectivityReport: ConnectivityReport?
    @Published var showPassword: Bool = false

    private var userRequestedStop: Bool = false
    private var quitting = false
    private var timer: Timer?

    init() {
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        let savedConfig = UserDefaults.standard.string(forKey: "turntfSpeaker.configPath")
        self.configPath = savedConfig ?? "\(home)/.config/turntf-speaker/pc.yaml"
        self.socketPath = "\(home)/.local/state/turntf-speaker/turntf-speaker.sock"
        self.configExists = FileManager.default.fileExists(atPath: self.configPath)
        startPolling()
    }

    func updateConfigPath(_ path: String) {
        configPath = path
        UserDefaults.standard.set(path, forKey: "turntfSpeaker.configPath")
        configExists = FileManager.default.fileExists(atPath: path)
        Task {
            await refresh()
            await loadConfig()
        }
    }

    func startPolling() {
        timer?.invalidate()
        timer = Timer.scheduledTimer(withTimeInterval: 1.5, repeats: true) { [weak self] _ in
            guard let self else { return }
            Task { @MainActor in
                await self.refresh()
            }
        }
        Task { await refresh() }
    }

    func refresh() async {
        configExists = FileManager.default.fileExists(atPath: configPath)
        let wasRunning = snapshot?.running == true
        let sock = socketPath
        let outcome = await Task.detached(priority: .utility) { () -> Result<DaemonSnapshot?, Error> in
            do {
                let snap: DaemonSnapshot = try UnixSocketHTTP.getJSON(socketPath: sock, path: "/v1/status")
                return .success(snap)
            } catch let err as POSIXError where err.code == .ENOENT || err.code == .ECONNREFUSED {
                return .success(nil)
            } catch {
                return .failure(error)
            }
        }.value

        switch outcome {
        case .success(let result):
            self.snapshot = result
            if wasRunning && result == nil && !userRequestedStop {
                if let tail = readLogTail(lines: 8), !tail.isEmpty {
                    self.errorMessage = "Daemon stopped unexpectedly:\n\(tail)"
                }
            }
            if result?.running == true {
                userRequestedStop = false
            }
        case .failure(let err):
            self.errorMessage = "IPC status error: \(err.localizedDescription)"
        }
    }

    func stopForQuit() async throws {
        quitting = true
        timer?.invalidate()
        do {
            let deadline = ContinuousClock.now + .seconds(10)
            while isBusy || isSavingConfig {
                guard ContinuousClock.now < deadline else { throw POSIXError(.ETIMEDOUT) }
                try await Task.sleep(for: .milliseconds(50))
            }
            guard let bin = resolveBinaryPath() else { throw POSIXError(.ENOENT) }
            let cfg = snapshot?.configPath ?? configPath
            // The IPC shutdown reply is only an acknowledgement. The CLI waits
            // for module cleanup (including output restoration) and IPC teardown.
            _ = try await Task.detached {
                try Self.runCLI(binary: bin, arguments: ["stop", "-c", cfg])
            }.value
        } catch {
            quitting = false
            startPolling()
            throw error
        }
    }

    func toggleDaemon() async {
        guard !quitting, !isBusy else { return }
        isBusy = true
        errorMessage = nil
        defer { isBusy = false }

        if snapshot?.running == true {
            userRequestedStop = true
            let sock = socketPath
            do {
                let _: ActionResponse = try await Task.detached {
                    try UnixSocketHTTP.postJSON(socketPath: sock, path: "/v1/shutdown", body: Optional<String>.none)
                }.value
                try? await Task.sleep(nanoseconds: 500_000_000)
                await refresh()
            } catch {
                errorMessage = error.localizedDescription
            }
            return
        }

        userRequestedStop = false
        triggerLocalNetworkAccess()
        do {
            guard let bin = resolveBinaryPath() else {
                errorMessage = "Could not locate turntf-speaker binary."
                return
            }
            let cfg = configPath
            let output = try await Task.detached {
                try Self.runCLI(binary: bin, arguments: ["toggle", "-c", cfg])
            }.value
            _ = output
            try? await Task.sleep(nanoseconds: 400_000_000)
            await refresh()
            if snapshot?.running != true, let tail = readLogTail(lines: 10), !tail.isEmpty {
                errorMessage = "Daemon exited after start:\n\(tail)"
            }
        } catch {
            if let tail = readLogTail(lines: 8), !tail.isEmpty {
                errorMessage = "\(error.localizedDescription)\n\(tail)"
            } else {
                errorMessage = error.localizedDescription
            }
        }
    }

    private func readLogTail(lines: Int) -> String? {
        let logPath: String
        if let configured = draftConfig?.daemon.logFile, !configured.isEmpty {
            logPath = configured
        } else if let stateDir = draftConfig?.daemon.stateDir, !stateDir.isEmpty {
            logPath = "\(stateDir)/turntf-speaker.log"
        } else {
            let home = FileManager.default.homeDirectoryForCurrentUser.path
            logPath = "\(home)/.local/state/turntf-speaker/turntf-speaker.log"
        }
        guard let content = try? String(contentsOfFile: logPath, encoding: .utf8) else {
            return nil
        }
        let allLines = content.split(separator: "\n", omittingEmptySubsequences: true)
        return allLines.suffix(lines).joined(separator: "\n")
    }

    private func triggerLocalNetworkAccess() {
        let browser = NWBrowser(for: .bonjour(type: "_turntf._tcp", domain: nil), using: .udp)
        browser.start(queue: .global(qos: .utility))
        DispatchQueue.global(qos: .utility).asyncAfter(deadline: .now() + 0.5) {
            browser.cancel()
        }
    }

    func setModuleEnabled(id: String, enabled: Bool) async {
        isBusy = true
        errorMessage = nil
        defer { isBusy = false }

        let sock = socketPath
        let op = enabled ? "enable" : "disable"
        do {
            let resp: ActionResponse = try await Task.detached {
                try UnixSocketHTTP.postJSON(socketPath: sock, path: "/v1/modules/\(id)/\(op)", body: Optional<String>.none)
            }.value
            if !resp.ok, let err = resp.error {
                errorMessage = err
            }
            await refresh()
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    func runAction(moduleID: String, action: String, params: [String: String] = [:]) async {
        isBusy = true
        errorMessage = nil
        defer { isBusy = false }

        struct Req: Encodable {
            let action: String
            let params: [String: String]
        }
        let sock = socketPath
        do {
            let resp: ActionResponse = try await Task.detached {
                try UnixSocketHTTP.postJSON(
                    socketPath: sock,
                    path: "/v1/modules/\(moduleID)/action",
                    body: Req(action: action, params: params)
                )
            }.value
            if !resp.ok, let err = resp.error {
                errorMessage = err
            }
            await refresh()
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    func initConfigIfNeededAndOpen() async {
        errorMessage = nil
        if !FileManager.default.fileExists(atPath: configPath) {
            guard let bin = resolveBinaryPath() else {
                errorMessage = "Could not locate turntf-speaker binary."
                return
            }
            let cfg = configPath
            do {
                _ = try await Task.detached {
                    try Self.runCLI(binary: bin, arguments: ["init-config", "-c", cfg])
                }.value
                configExists = true
            } catch {
                errorMessage = error.localizedDescription
                return
            }
        }
        NSWorkspace.shared.open(URL(fileURLWithPath: configPath))
    }

    func runDoctor() async {
        errorMessage = nil
        guard let bin = resolveBinaryPath() else {
            errorMessage = "Could not locate turntf-speaker binary."
            return
        }
        let cfg = configPath
        do {
            let output = try await Task.detached {
                try Self.runCLI(binary: bin, arguments: ["doctor", "-c", cfg])
            }.value
            doctorOutput = output
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    func pickConfigFile() {
        let panel = NSOpenPanel()
        panel.canChooseFiles = true
        panel.canChooseDirectories = false
        panel.allowsMultipleSelection = false
        panel.message = "Select turntf-speaker pc.yaml configuration"
        if panel.runModal() == .OK, let url = panel.url {
            updateConfigPath(url.path)
        }
    }

    func loadConfig() async {
        configLoadError = nil
        configSaveBanner = nil
        guard let bin = resolveBinaryPath() else {
            configLoadError = "Could not locate turntf-speaker binary."
            return
        }
        let cfg = configPath
        do {
            let output = try await Task.detached {
                try Self.runCLI(binary: bin, arguments: ["config", "get", "-c", cfg])
            }.value
            let doc = try JSONDecoder().decode(ConfigDocument.self, from: Data(output.utf8))
            configDoc = doc
            draftConfig = doc.config
            configExists = doc.exists
            if !doc.valid, let valErr = doc.validationError {
                configLoadError = valErr
            }
        } catch {
            configLoadError = error.localizedDescription
        }
    }

    func saveConfig(restartIfRunning: Bool = false) async {
        guard !quitting, let draft = draftConfig else { return }
        isSavingConfig = true
        configLoadError = nil
        configSaveBanner = nil
        defer { isSavingConfig = false }

        guard let bin = resolveBinaryPath() else {
            configLoadError = "Could not locate turntf-speaker binary."
            return
        }
        let cfgPath = configPath
        do {
            let inputData = try JSONEncoder().encode(draft)
            let output = try await Task.detached {
                try Self.runCLI(binary: bin, arguments: ["config", "set", "-c", cfgPath], inputData: inputData)
            }.value
            let resp = try JSONDecoder().decode(ConfigSaveResponse.self, from: Data(output.utf8))
            draftConfig = resp.config
            configDoc = ConfigDocument(exists: true, path: resp.path, valid: true, validationError: nil, config: resp.config)
            configExists = true
            configSaveBanner = "Saved to \(resp.path)"
            if !quitting && restartIfRunning && snapshot?.running == true {
                await toggleDaemon()
                if snapshot?.running != true {
                    await toggleDaemon()
                }
                configSaveBanner = "Saved & restarted daemon"
            }
        } catch {
            configLoadError = error.localizedDescription
        }
    }

    func testConnectivity() async {
        isTestingConnectivity = true
        configLoadError = nil
        defer { isTestingConnectivity = false }

        guard let bin = resolveBinaryPath() else {
            configLoadError = "Could not locate turntf-speaker binary."
            return
        }
        let cfgPath = configPath
        let draft = draftConfig
        do {
            let inputData: Data? = try draft.map { try JSONEncoder().encode($0) }
            let args = inputData != nil
                ? ["test-connection", "--stdin", "--json"]
                : ["test-connection", "-c", cfgPath, "--json"]
            let output = try await Task.detached {
                try Self.runCLI(binary: bin, arguments: args, inputData: inputData)
            }.value
            let report = try JSONDecoder().decode(ConnectivityReport.self, from: Data(output.utf8))
            connectivityReport = report
        } catch {
            configLoadError = error.localizedDescription
        }
    }

    func resolveBinaryPath() -> String? {
        let fm = FileManager.default
        let home = fm.homeDirectoryForCurrentUser.path
        var candidates: [String] = []
        if let execDir = Bundle.main.executableURL?.deletingLastPathComponent().path {
            candidates.append("\(execDir)/turntf-speaker")
            candidates.append("\(execDir)/turntf-speaker-darwin-arm64")
        }
        candidates.append("\(home)/dev/turntf-speaker/bin/turntf-speaker-darwin-arm64")
        candidates.append("\(home)/dev/turntf-speaker/bin/turntf-speaker")
        candidates.append("/opt/homebrew/bin/turntf-speaker")
        candidates.append("/usr/local/bin/turntf-speaker")

        return candidates.first { fm.isExecutableFile(atPath: $0) }
    }

    nonisolated private static func runCLI(binary: String, arguments: [String], inputData: Data? = nil) throws -> String {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: binary)
        proc.arguments = arguments

        // Ensure Homebrew binaries (ffmpeg, SwitchAudioSource) are visible even from Finder launch.
        var env = ProcessInfo.processInfo.environment
        let existingPath = env["PATH"] ?? "/usr/bin:/bin:/usr/sbin:/sbin"
        if !existingPath.contains("/opt/homebrew/bin") {
            env["PATH"] = "/opt/homebrew/bin:/usr/local/bin:\(existingPath)"
        }
        proc.environment = env

        let pipe = Pipe()
        proc.standardOutput = pipe
        proc.standardError = pipe
        var inPipe: Pipe?
        if inputData != nil {
            let p = Pipe()
            proc.standardInput = p
            inPipe = p
        }
        try proc.run()
        if let inputData, let inPipe {
            inPipe.fileHandleForWriting.write(inputData)
            try? inPipe.fileHandleForWriting.close()
        }

        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        proc.waitUntilExit()
        let text = String(data: data, encoding: .utf8) ?? ""
        if proc.terminationStatus != 0 {
            throw NSError(
                domain: "TurntfSpeakerUI",
                code: Int(proc.terminationStatus),
                userInfo: [NSLocalizedDescriptionKey: text.trimmingCharacters(in: .whitespacesAndNewlines)]
            )
        }
        return text
    }

    var menuBarSummaryText: String {
        guard let snap = snapshot, snap.running else { return "" }
        if let audio = snap.modules.first(where: { $0.id == "audio" }),
           let router = audio.audioDetails?.router {
            if router.mode == "DIRECT" {
                if let rtt = router.lastRTTMs {
                    return "DIRECT \(rtt)ms"
                }
                return "DIRECT"
            }
            return "RELAY"
        }
        return "ON"
    }
}

enum UnixSocketHTTP {
    static func getJSON<T: Decodable>(socketPath: String, path: String) throws -> T {
        let data = try request(socketPath: socketPath, method: "GET", path: path, body: nil)
        return try JSONDecoder().decode(T.self, from: data)
    }

    static func postJSON<B: Encodable, T: Decodable>(socketPath: String, path: String, body: B?) throws -> T {
        var payload: Data?
        if let body {
            payload = try JSONEncoder().encode(body)
        }
        let data = try request(socketPath: socketPath, method: "POST", path: path, body: payload)
        return try JSONDecoder().decode(T.self, from: data)
    }

    static func request(socketPath: String, method: String, path: String, body: Data?) throws -> Data {
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        if fd < 0 {
            throw POSIXError(.init(rawValue: errno) ?? .EIO)
        }
        defer { close(fd) }

        var tv = timeval(tv_sec: 2, tv_usec: 0)
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
        setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))

        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let pathBytes = Array(socketPath.utf8)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path)
        guard pathBytes.count < maxLen else {
            throw NSError(domain: "UnixSocketHTTP", code: 1, userInfo: [NSLocalizedDescriptionKey: "Socket path too long"])
        }
        withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
            ptr.withMemoryRebound(to: CChar.self, capacity: maxLen) { cPtr in
                for i in 0..<pathBytes.count {
                    cPtr[i] = CChar(bitPattern: pathBytes[i])
                }
                cPtr[pathBytes.count] = 0
            }
        }

        let addrLen = socklen_t(MemoryLayout<sa_family_t>.size + pathBytes.count + 1)
        let res = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sockPtr in
                Darwin.connect(fd, sockPtr, addrLen)
            }
        }
        if res != 0 {
            throw POSIXError(.init(rawValue: errno) ?? .ECONNREFUSED)
        }

        var header = "\(method) \(path) HTTP/1.0\r\nHost: unix\r\nConnection: close\r\n"
        if let body {
            header += "Content-Type: application/json\r\nContent-Length: \(body.count)\r\n"
        }
        header += "\r\n"

        var reqData = Data(header.utf8)
        if let body {
            reqData.append(body)
        }

        try reqData.withUnsafeBytes { rawBuf in
            guard let base = rawBuf.baseAddress else { return }
            var total = 0
            while total < rawBuf.count {
                let n = Darwin.write(fd, base.advanced(by: total), rawBuf.count - total)
                if n <= 0 {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                total += n
            }
        }

        var responseData = Data()
        var buf = [UInt8](repeating: 0, count: 4096)
        while true {
            let n = Darwin.read(fd, &buf, buf.count)
            if n > 0 {
                responseData.append(contentsOf: buf[0..<n])
            } else if n == 0 {
                break
            } else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
        }

        let separator = Data("\r\n\r\n".utf8)
        guard let range = responseData.range(of: separator) else {
            throw NSError(domain: "UnixSocketHTTP", code: 2, userInfo: [NSLocalizedDescriptionKey: "Invalid HTTP response"])
        }
        let headerText = String(data: responseData[..<range.lowerBound], encoding: .utf8)?.lowercased() ?? ""
        let rawBody = Data(responseData[range.upperBound...])
        if headerText.contains("transfer-encoding: chunked") {
            return decodeChunkedBody(rawBody)
        }
        return rawBody
    }

    private static func decodeChunkedBody(_ data: Data) -> Data {
        var out = Data()
        var idx = data.startIndex
        let crlf = Data("\r\n".utf8)
        while idx < data.endIndex {
            guard let lineEnd = data[idx...].range(of: crlf) else { break }
            let sizeStr = String(data: data[idx..<lineEnd.lowerBound], encoding: .utf8)?
                .split(separator: ";").first?
                .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            guard let chunkSize = Int(sizeStr, radix: 16), chunkSize >= 0 else { break }
            idx = lineEnd.upperBound
            if chunkSize == 0 { break }
            guard let chunkEnd = data.index(idx, offsetBy: chunkSize, limitedBy: data.endIndex) else { break }
            out.append(data[idx..<chunkEnd])
            idx = chunkEnd
            if data[idx...].starts(with: crlf) {
                idx = data.index(idx, offsetBy: 2)
            }
        }
        return out.isEmpty ? data : out
    }
}
