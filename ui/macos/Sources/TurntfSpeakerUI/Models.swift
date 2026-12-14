import Foundation

struct DaemonSnapshot: Codable {
    var running: Bool
    var pid: Int
    var startedAt: String?
    var uptimeSec: Int64
    var configPath: String?
    var socketPath: String?
    var turntf: TurntfStatus
    var modules: [ModuleSnapshot]
    var logs: [LogEntry]?

    enum CodingKeys: String, CodingKey {
        case running, pid, turntf, modules, logs
        case startedAt = "started_at"
        case uptimeSec = "uptime_sec"
        case configPath = "config_path"
        case socketPath = "socket_path"
    }
}

struct TurntfStatus: Codable {
    var baseURL: String
    var baseURLs: [String]?
    var connected: Bool
    var loginCount: UInt64
    var sessionID: String?
    var servingNodeID: Int64?
    var lastError: String?
    var peerNodeID: Int64
    var peerUserID: Int64
    var peerRule: String

    enum CodingKeys: String, CodingKey {
        case connected
        case baseURL = "base_url"
        case baseURLs = "base_urls"
        case loginCount = "login_count"
        case sessionID = "session_id"
        case servingNodeID = "serving_node_id"
        case lastError = "last_error"
        case peerNodeID = "peer_node_id"
        case peerUserID = "peer_user_id"
        case peerRule = "peer_rule"
    }
}

struct LogEntry: Codable, Identifiable, Hashable {
    var id: String { "\(timestamp)-\(message)" }
    var timestamp: String
    var message: String
}

struct ActionDescriptor: Codable, Identifiable, Hashable {
    var id: String
    var label: String
    var kind: String
    var param: String?
    var options: [String]?
    var current: String?
}

struct ModuleSnapshot: Codable, Identifiable {
    var id: String
    var displayName: String
    var description: String
    var enabled: Bool
    var state: String
    var summary: String
    var lastError: String?
    var updatedAt: String?
    var actions: [ActionDescriptor]?
    var audioDetails: AudioModuleDetails?
    var mediaDetails: MediaModuleDetails?

    enum CodingKeys: String, CodingKey {
        case id, description, enabled, state, summary, actions, details
        case displayName = "display_name"
        case lastError = "last_error"
        case updatedAt = "updated_at"
    }

    init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        self.id = try container.decode(String.self, forKey: .id)
        self.displayName = try container.decode(String.self, forKey: .displayName)
        self.description = try container.decode(String.self, forKey: .description)
        self.enabled = try container.decode(Bool.self, forKey: .enabled)
        self.state = try container.decode(String.self, forKey: .state)
        self.summary = try container.decode(String.self, forKey: .summary)
        self.lastError = try container.decodeIfPresent(String.self, forKey: .lastError)
        self.updatedAt = try container.decodeIfPresent(String.self, forKey: .updatedAt)
        self.actions = try container.decodeIfPresent([ActionDescriptor].self, forKey: .actions)
        if self.id == "audio" {
            self.audioDetails = try? container.decodeIfPresent(AudioModuleDetails.self, forKey: .details)
        } else if self.id == "media" {
            self.mediaDetails = try? container.decodeIfPresent(MediaModuleDetails.self, forKey: .details)
        }
    }

    func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(id, forKey: .id)
        try container.encode(displayName, forKey: .displayName)
        try container.encode(description, forKey: .description)
        try container.encode(enabled, forKey: .enabled)
        try container.encode(state, forKey: .state)
        try container.encode(summary, forKey: .summary)
        try container.encodeIfPresent(lastError, forKey: .lastError)
        try container.encodeIfPresent(updatedAt, forKey: .updatedAt)
        try container.encodeIfPresent(actions, forKey: .actions)
        if let audioDetails {
            try container.encode(audioDetails, forKey: .details)
        } else if let mediaDetails {
            try container.encode(mediaDetails, forKey: .details)
        }
    }
}

struct MediaModuleDetails: Codable {
    var backend: String
    var activeBackend: String
    var mediaControlAvailable: Bool
    var state: AudioMediaStateSnapshot
    var statesSent: UInt64
    var commandsReceived: UInt64
    var commandsExecuted: UInt64
    var commandsRejected: UInt64

    enum CodingKeys: String, CodingKey {
        case backend, state
        case activeBackend = "active_backend"
        case mediaControlAvailable = "media_control_available"
        case statesSent = "states_sent"
        case commandsReceived = "commands_received"
        case commandsExecuted = "commands_executed"
        case commandsRejected = "commands_rejected"
    }
}

struct AudioMediaStateSnapshot: Codable {
    var active: Bool
    var playbackState: String
    var title: String
    var artist: String
    var album: String
    var app: String
    var durationMs: Int64
    var positionMs: Int64
    var playbackRate: Double
    var timestampMs: Int64?

    enum CodingKeys: String, CodingKey {
        case active, title, artist, album, app
        case playbackState = "playback_state"
        case durationMs = "duration_ms"
        case positionMs = "position_ms"
        case playbackRate = "playback_rate"
        case timestampMs = "timestamp_ms"
    }

    func extrapolatedPositionMs(at date: Date) -> Int64 {
        var pos = max(0, positionMs)
        if active && playbackState == "playing", let ts = timestampMs, ts > 0 {
            let nowMs = Int64(date.timeIntervalSince1970 * 1000.0)
            if nowMs > ts {
                let rate = playbackRate > 0 ? playbackRate : 1.0
                pos += Int64((Double(nowMs - ts) * rate).rounded())
            }
        }
        if durationMs > 0 {
            pos = min(durationMs, pos)
        }
        return pos
    }
}

struct AudioModuleDetails: Codable {
    var backend: String?
    var frameDurationMs: Int?
    var bufferFrames: Int?
    var virtualDevice: String
    var previousDevice: String?
    var deviceActive: Bool
    var restoredTo: String?
    var bitrate: String
    var localRTPPort: Int
    var localRTCPPort: Int
    var relayListen: String?
    var relayState: String
    var relayPacketsSent: UInt64
    var relayBytesSent: UInt64
    var relayPacketsDropped: UInt64
    var relayOpens: UInt64
    var router: RouterSnapshot

    enum CodingKeys: String, CodingKey {
        case backend, bitrate, router
        case frameDurationMs = "frame_duration_ms"
        case bufferFrames = "buffer_frames"
        case virtualDevice = "virtual_device"
        case previousDevice = "previous_device"
        case deviceActive = "device_active"
        case restoredTo = "restored_to"
        case localRTPPort = "local_rtp_port"
        case localRTCPPort = "local_rtcp_port"
        case relayListen = "relay_listen"
        case relayState = "relay_state"
        case relayPacketsSent = "relay_packets_sent"
        case relayBytesSent = "relay_bytes_sent"
        case relayPacketsDropped = "relay_packets_dropped"
        case relayOpens = "relay_opens"
    }
}

struct RouterSnapshot: Codable {
    var mode: String
    var override: String
    var target: String
    var activeIP: String?
    var audioUDPPort: Int
    var probeUDPPort: Int
    var lastRTTMs: Int64?
    var directPackets: UInt64
    var relayPackets: UInt64
    var droppedPackets: UInt64
    var transitions: UInt64
    var candidates: [CandidateSnapshot]?

    enum CodingKeys: String, CodingKey {
        case mode, override, target, transitions, candidates
        case activeIP = "active_ip"
        case audioUDPPort = "audio_udp_port"
        case probeUDPPort = "probe_udp_port"
        case lastRTTMs = "last_rtt_ms"
        case directPackets = "direct_packets"
        case relayPackets = "relay_packets"
        case droppedPackets = "dropped_packets"
    }
}

struct CandidateSnapshot: Codable, Identifiable {
    var id: String { ip }
    var ip: String
    var source: String
    var lastRTTMs: Int64?
    var consecutiveSuccess: Int
    var consecutiveFail: Int
    var lastError: String?
    var lastProbedAt: String?

    enum CodingKeys: String, CodingKey {
        case ip, source
        case lastRTTMs = "last_rtt_ms"
        case consecutiveSuccess = "consecutive_success"
        case consecutiveFail = "consecutive_fail"
        case lastError = "last_error"
        case lastProbedAt = "last_probed_at"
    }
}

struct ActionResponse: Codable {
    var ok: Bool
    var error: String?
}

struct ConfigDocument: Codable {
    var exists: Bool
    var path: String
    var valid: Bool
    var validationError: String?
    var config: EditableConfig

    enum CodingKeys: String, CodingKey {
        case exists, path, valid, config
        case validationError = "validation_error"
    }
}

struct ConfigSaveResponse: Codable {
    var ok: Bool
    var path: String
    var config: EditableConfig
}

struct EditableConfig: Codable, Equatable {
    var audio: EditableAudioConfig
    var media: EditableMediaConfig
    var probe: EditableProbeConfig
    var turntf: EditableTurntfConfig
    var peer: EditablePeerConfig
    var daemon: EditableDaemonConfig
}

struct EditableAudioConfig: Codable, Equatable {
    var enabled: Bool?
    var backend: String?
    var device: String
    var bitrate: String
    var frameDurationMs: Int?
    var bufferFrames: Int?
    var localRTPPort: Int
    var localRTCPPort: Int
    var relayUDPPort: Int
    var ffmpegPath: String?
    var switchPath: String?

    enum CodingKeys: String, CodingKey {
        case enabled, backend, device, bitrate
        case frameDurationMs = "frame_duration_ms"
        case bufferFrames = "buffer_frames"
        case localRTPPort = "local_rtp_port"
        case localRTCPPort = "local_rtcp_port"
        case relayUDPPort = "relay_udp_port"
        case ffmpegPath = "ffmpeg_path"
        case switchPath = "switch_audio_source_path"
    }
}

struct EditableMediaConfig: Codable, Equatable {
    var enabled: Bool?
    var backend: String?
    var mediaControlPath: String?
    var pollInterval: String?

    enum CodingKeys: String, CodingKey {
        case enabled, backend
        case mediaControlPath = "media_control_path"
        case pollInterval = "poll_interval"
    }
}

struct EditableProbeConfig: Codable, Equatable {
    var interval: String
    var timeout: String
    var directThresholdRTT: String
    var upSuccessCount: Int
    var downFailCount: Int
    var fallbackLANIPs: [String]
    var defaultAudioPort: Int?
    var defaultProbePort: Int?

    enum CodingKeys: String, CodingKey {
        case interval, timeout
        case directThresholdRTT = "direct_threshold_rtt"
        case upSuccessCount = "up_success_count"
        case downFailCount = "down_fail_count"
        case fallbackLANIPs = "fallback_lan_ips"
        case defaultAudioPort = "default_audio_port"
        case defaultProbePort = "default_probe_port"
    }
}

struct EditableTurntfConfig: Codable, Equatable {
    var baseURLs: [String]
    var credentials: EditableCredentialsConfig
    var requestTimeout: String?
    var pingInterval: String?

    enum CodingKeys: String, CodingKey {
        case credentials
        case baseURLs = "base_url"
        case requestTimeout = "request_timeout"
        case pingInterval = "ping_interval"
    }
}

struct EditableCredentialsConfig: Codable, Equatable {
    var nodeID: Int64?
    var userID: Int64?
    var loginName: String?
    var password: EditablePasswordConfig

    enum CodingKeys: String, CodingKey {
        case password
        case nodeID = "node_id"
        case userID = "user_id"
        case loginName = "login_name"
    }
}

struct EditablePasswordConfig: Codable, Equatable {
    var source: String
    var value: String
}

struct EditableUserRefConfig: Codable, Equatable {
    var nodeID: Int64
    var userID: Int64

    enum CodingKeys: String, CodingKey {
        case nodeID = "node_id"
        case userID = "user_id"
    }
}

struct EditablePeerConfig: Codable, Equatable {
    var serverUser: EditableUserRefConfig
    var remoteRule: String
    var handshakeTimeout: String?
    var udpIdleTimeout: String?

    enum CodingKeys: String, CodingKey {
        case serverUser = "server_user"
        case remoteRule = "remote_rule"
        case handshakeTimeout = "handshake_timeout"
        case udpIdleTimeout = "udp_idle_timeout"
    }
}

struct EditableDaemonConfig: Codable, Equatable {
    var stateDir: String?
    var socketPath: String?
    var pidFile: String?
    var logFile: String?

    enum CodingKeys: String, CodingKey {
        case stateDir = "state_dir"
        case socketPath = "socket_path"
        case pidFile = "pid_file"
        case logFile = "log_file"
    }
}

struct EndpointTestResult: Codable, Identifiable {
    var id: String { url }
    var url: String
    var ok: Bool
    var status: String
    var latencyMs: Int64
    var servingNodeID: Int64?
    var userNodeID: Int64?
    var userID: Int64?
    var error: String?

    enum CodingKeys: String, CodingKey {
        case url, ok, status, error
        case latencyMs = "latency_ms"
        case servingNodeID = "serving_node_id"
        case userNodeID = "user_node_id"
        case userID = "user_id"
    }
}

struct LANProbeTestResult: Codable, Identifiable {
    var id: String { "\(ip):\(port)" }
    var ip: String
    var port: Int
    var ok: Bool
    var latencyMs: Int64?
    var error: String?

    enum CodingKeys: String, CodingKey {
        case ip, port, ok, error
        case latencyMs = "latency_ms"
    }
}

struct ConnectivityReport: Codable {
    var ok: Bool
    var testedAt: String?
    var summary: String
    var endpoints: [EndpointTestResult]
    var lanProbes: [LANProbeTestResult]?
    var reachableCount: Int
    var totalCount: Int

    enum CodingKeys: String, CodingKey {
        case ok, summary, endpoints
        case testedAt = "tested_at"
        case lanProbes = "lan_probes"
        case reachableCount = "reachable_count"
        case totalCount = "total_count"
    }
}
