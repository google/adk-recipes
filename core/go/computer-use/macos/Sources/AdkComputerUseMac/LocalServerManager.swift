// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import Darwin
import Foundation
import Security

struct LocalServerInfo: Sendable {
    let serverURL: URL
    let hostId: String
    let secret: String
}

/// Stores and resolves `GEMINI_API_KEY` from `~/.config/adk-computer-use/api_key` (0600)
/// or environment variables (`GEMINI_API_KEY` / `GOOGLE_API_KEY`) without triggering
/// macOS Keychain prompts.
struct APIKeyStore: Sendable {
    static var configDirectoryURL: URL {
        FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".config/adk-computer-use", isDirectory: true)
    }

    static var apiKeyFileURL: URL {
        configDirectoryURL.appendingPathComponent("api_key", isDirectory: false)
    }

    func loadFromFile() -> String? {
        guard let data = try? Data(contentsOf: Self.apiKeyFileURL),
              let raw = String(data: data, encoding: .utf8)
        else {
            return nil
        }
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    func saveToFile(_ apiKey: String) throws {
        let trimmed = apiKey.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty {
            try deleteFile()
            return
        }
        let dir = Self.configDirectoryURL
        try FileManager.default.createDirectory(
            at: dir,
            withIntermediateDirectories: true,
            attributes: [.posixPermissions: 0o700]
        )
        _ = Darwin.chmod(dir.path, 0o700)

        let path = Self.apiKeyFileURL.path
        let fd = Darwin.open(path, O_WRONLY | O_CREAT | O_TRUNC | O_NOFOLLOW, S_IRUSR | S_IWUSR)
        guard fd >= 0 else {
            throw LocalServerError.tempFileFailed(errno)
        }
        defer { Darwin.close(fd) }
        _ = Darwin.fchmod(fd, S_IRUSR | S_IWUSR)

        let data = Data((trimmed + "\n").utf8)
        let written: Int = data.withUnsafeBytes { rawBuf in
            guard let base = rawBuf.baseAddress else { return 0 }
            var total = 0
            while total < data.count {
                let n = Darwin.write(fd, base.advanced(by: total), data.count - total)
                if n <= 0 {
                    return -1
                }
                total += n
            }
            return total
        }
        guard written == data.count else {
            throw LocalServerError.tempFileFailed(errno)
        }
    }

    func deleteFile() throws {
        let url = Self.apiKeyFileURL
        if FileManager.default.fileExists(atPath: url.path) {
            try FileManager.default.removeItem(at: url)
        }
    }

    func environmentAPIKey() -> String? {
        let env = ProcessInfo.processInfo.environment
        if let key = env["GEMINI_API_KEY"]?.trimmingCharacters(in: .whitespacesAndNewlines), !key.isEmpty {
            return key
        }
        if let key = env["GOOGLE_API_KEY"]?.trimmingCharacters(in: .whitespacesAndNewlines), !key.isEmpty {
            return key
        }
        return nil
    }

    /// Resolves `GEMINI_API_KEY` from `~/.config/adk-computer-use/api_key` first (so in-app
    /// saves take effect cleanly), falling back to `GEMINI_API_KEY` / `GOOGLE_API_KEY`.
    func resolveAPIKey() -> String? {
        if let stored = loadFromFile() {
            return stored
        }
        return environmentAPIKey()
    }
}

enum LocalServerError: Error, LocalizedError, Equatable, Sendable {
    case binaryNotFound([String])
    case signatureMismatch(String)
    case portAllocationFailed(Int32)
    case randomGenerationFailed(OSStatus)
    case tempFileFailed(Int32)
    case spawnFailed(String)
    case exitedEarly(Int32)
    case startupTimeout

    var errorDescription: String? {
        switch self {
        case .binaryNotFound(let searched):
            return "Bundled ADK Computer Use server binary not found. Searched: \(searched.joined(separator: ", "))"
        case .signatureMismatch(let path):
            return "Server binary at \(path) has a different code signature than adk-computer-use.app. Rebuild with ./macos/build-app.sh so both share the same signing identity."
        case .portAllocationFailed(let code):
            return "Could not allocate a free loopback port (errno \(code))."
        case .randomGenerationFailed(let status):
            return "Failed to generate ephemeral local auth secret (OSStatus \(status))."
        case .tempFileFailed(let code):
            return "Failed to create secure 0600 temp file (errno \(code))."
        case .spawnFailed(let message):
            return "Failed to launch embedded ADK Computer Use server: \(message)"
        case .exitedEarly(let status):
            return "Embedded ADK Computer Use server exited unexpectedly (status \(status))."
        case .startupTimeout:
            return "Embedded ADK Computer Use server did not become ready within 5 seconds."
        }
    }
}

/// Manages the lifecycle of the `adk-computer-use-server` child process in
/// single-process standalone local mode.
@MainActor
final class LocalServerManager {
    static let localHostId = "local-desktop"
    static let readinessTimeoutSeconds: TimeInterval = 5.0
    static let pollIntervalNanoseconds: UInt64 = 50_000_000
    static let maxPortBindAttempts = 3
    static let maxCrashRestartAttempts = 5

    var onServerRestarted: (@MainActor (LocalServerInfo) -> Void)?
    var onServerCrashExhausted: (@MainActor (Error) -> Void)?

    private let apiKeyStore: APIKeyStore
    private let urlSession: URLSession

    private var process: Process?
    private var stdinPipe: Pipe?
    private var logHandle: FileHandle?
    private var hasTruncatedLogForAppLaunch: Bool = false
    private var pendingTempFiles: [URL] = []
    private var isIntentionalStop: Bool = false
    private var crashRestartAttempts: Int = 0
    private var crashRestartTask: Task<Void, Never>?
    private var lastAPIKeyOverride: String?
    private var lastStableStartUptime: TimeInterval = 0

    private(set) var currentInfo: LocalServerInfo?

    init(apiKeyStore: APIKeyStore = APIKeyStore()) {
        self.apiKeyStore = apiKeyStore
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = 1.0
        config.timeoutIntervalForResource = 2.0
        config.waitsForConnectivity = false
        self.urlSession = URLSession(configuration: config)
    }

    var isRunning: Bool {
        process?.isRunning ?? false
    }

    /// Starts (or restarts) the local Go server on an ephemeral loopback port
    /// with a fresh 32-byte random HMAC secret, retrying port bind races up to 3 times.
    func start(apiKey: String? = nil) async throws -> LocalServerInfo {
        return try await startInternal(apiKey: apiKey, resetCrashCounter: true, fromCrashRestart: false)
    }

    private func startInternal(
        apiKey: String?,
        resetCrashCounter: Bool,
        fromCrashRestart: Bool = false
    ) async throws -> LocalServerInfo {
        if !fromCrashRestart {
            crashRestartTask?.cancel()
            crashRestartTask = nil
            isIntentionalStop = false
        } else if isIntentionalStop || Task.isCancelled {
            throw CancellationError()
        }
        lastAPIKeyOverride = apiKey
        if resetCrashCounter {
            crashRestartAttempts = 0
        }
        await cleanupForRestart(fromCrashRestart: fromCrashRestart)
        if isIntentionalStop || Task.isCancelled {
            throw CancellationError()
        }

        let binaryURL = try Self.locateServerBinary()
        let savedFileKey = apiKeyStore.loadFromFile()
        let explicitKeyOverride: String? = {
            guard let raw = apiKey?.trimmingCharacters(in: .whitespacesAndNewlines), !raw.isEmpty else {
                return nil
            }
            // The Go server loads ~/.config/adk-computer-use/api_key directly so it can
            // distinguish saved-file keys from environment keys and hot-reload changes.
            if raw == savedFileKey || raw == apiKeyStore.environmentAPIKey() {
                return nil
            }
            return raw
        }()

        var lastError: Error = LocalServerError.startupTimeout
        for attempt in 1...Self.maxPortBindAttempts {
            try Task.checkCancellation()
            if isIntentionalStop {
                throw CancellationError()
            }
            var attemptSucceeded = false
            defer {
                if !attemptSucceeded {
                    cleanupTempFiles()
                }
            }

            let port = try Self.pickFreeLoopbackPort()
            let secret = try Self.generateRandomHexSecret(byteCount: 32)

            let tokenFile = try Self.writeSecureTempFile(
                prefix: "adk-computer-use-tok",
                contents: "\(Self.localHostId):\(secret)\n"
            )
            pendingTempFiles.append(tokenFile)

            // Preserve all environment credentials (Vertex AI ADC/project and shell
            // GEMINI_API_KEY) so Settings can switch live between Auto, AI Studio, and
            // Vertex AI without restarting the server or deleting saved keys.
            var env = ProcessInfo.processInfo.environment
            env["PATH"] = Self.augmentedChildPATH(existing: env["PATH"])

            var args = [
                "serve",
                "--addr", "127.0.0.1:\(port)",
                "--local-token-file", tokenFile.path,
                "--exit-on-stdin-eof",
            ]
            if let key = explicitKeyOverride {
                let file = try Self.writeSecureTempFile(
                    prefix: "adk-computer-use-key",
                    contents: "\(key)\n"
                )
                pendingTempFiles.append(file)
                args.append(contentsOf: ["--api-key-file", file.path])
            }

            // Session Flight Recorder is strictly OFF by default on normal app launches.
            // Enable ONLY when explicitly launched in dev mode (`--record-session`,
            // `ADK_COMPUTER_USE_RECORD_SESSION=1`, or `ADK_COMPUTER_USE_DEV=1`).
            if Self.shouldRecordSession(environment: env, arguments: CommandLine.arguments) {
                args.append("--record-session")
                env["ADK_COMPUTER_USE_RECORD_SESSION"] = "1"
            }

            let proc = Process()
            proc.executableURL = binaryURL
            proc.arguments = args
            proc.environment = env

            let shouldTruncate = !self.hasTruncatedLogForAppLaunch
            let handle = Self.openServerLogHandle(truncate: shouldTruncate)
            if handle != nil {
                self.hasTruncatedLogForAppLaunch = true
            }
            self.logHandle = handle
            proc.standardOutput = handle ?? FileHandle.nullDevice
            proc.standardError = handle ?? FileHandle.nullDevice

            // Attach a stdin pipe so the child receives EOF and exits if the parent crashes.
            let pipe = Pipe()
            self.stdinPipe = pipe
            proc.standardInput = pipe

            do {
                try proc.run()
            } catch {
                closeStdinPipe()
                closeLogHandle()
                cleanupTempFiles()
                throw LocalServerError.spawnFailed(error.localizedDescription)
            }
            self.process = proc

            guard let serverURL = URL(string: "http://127.0.0.1:\(port)"),
                  let statusURL = URL(string: "http://127.0.0.1:\(port)/api/status")
            else {
                if self.process === proc {
                    await cleanupForRestart(fromCrashRestart: true)
                }
                throw LocalServerError.portAllocationFailed(0)
            }

            do {
                try await waitUntilReady(statusURL: statusURL, process: proc)
                try Task.checkCancellation()
                if isIntentionalStop || self.process !== proc {
                    if self.process === proc {
                        await cleanupForRestart(fromCrashRestart: true)
                    }
                    throw CancellationError()
                }
                guard proc.isRunning else {
                    throw LocalServerError.exitedEarly(proc.terminationStatus)
                }
            } catch is CancellationError {
                if self.process === proc {
                    await cleanupForRestart(fromCrashRestart: true)
                }
                throw CancellationError()
            } catch {
                if self.process === proc {
                    await cleanupForRestart(fromCrashRestart: true)
                }
                lastError = error
                if case LocalServerError.exitedEarly = error,
                   attempt < Self.maxPortBindAttempts,
                   !Task.isCancelled,
                   !isIntentionalStop
                {
                    try await Task.sleep(nanoseconds: 100_000_000)
                    continue
                }
                throw error
            }

            // The server deletes these files immediately after reading; clean up defensively.
            cleanupTempFiles()

            proc.terminationHandler = { [weak self] terminated in
                let status = terminated.terminationStatus
                let box = UncheckedProcessBox(process: terminated)
                Task { @MainActor [weak self] in
                    self?.handleProcessTerminated(box.process, status: status)
                }
            }
            guard proc.isRunning else {
                let status = proc.terminationStatus
                if self.process === proc {
                    await cleanupForRestart(fromCrashRestart: true)
                }
                lastError = LocalServerError.exitedEarly(status)
                if attempt < Self.maxPortBindAttempts,
                   !Task.isCancelled,
                   !isIntentionalStop
                {
                    try await Task.sleep(nanoseconds: 100_000_000)
                    continue
                }
                throw lastError
            }

            attemptSucceeded = true
            let info = LocalServerInfo(
                serverURL: serverURL,
                hostId: Self.localHostId,
                secret: secret
            )
            self.currentInfo = info
            self.lastStableStartUptime = ProcessInfo.processInfo.systemUptime
            Self.writeLocalServerURLFile(serverURL)
            return info
        }
        throw lastError
    }

    private func handleProcessTerminated(_ terminated: Process, status: Int32) {
        guard process === terminated, !isIntentionalStop else { return }
        process = nil
        currentInfo = nil
        closeStdinPipe()
        closeLogHandle()
        cleanupTempFiles()
        Self.removeLocalServerURLFile()

        if lastStableStartUptime > 0,
           (ProcessInfo.processInfo.systemUptime - lastStableStartUptime) >= 60.0
        {
            crashRestartAttempts = 0
        }

        guard crashRestartAttempts < Self.maxCrashRestartAttempts else {
            onServerCrashExhausted?(LocalServerError.exitedEarly(status))
            return
        }

        crashRestartAttempts += 1
        let delaySeconds = min(1.0 * pow(2.0, Double(crashRestartAttempts - 1)), 16.0)
        let delayNs = UInt64(delaySeconds * 1_000_000_000.0)
        let savedKey = lastAPIKeyOverride

        crashRestartTask?.cancel()
        crashRestartTask = Task { @MainActor [weak self] in
            do {
                try await Task.sleep(nanoseconds: delayNs)
                guard let self, !self.isIntentionalStop, !Task.isCancelled else { return }
                let info = try await self.startInternal(
                    apiKey: savedKey,
                    resetCrashCounter: false,
                    fromCrashRestart: true
                )
                guard !self.isIntentionalStop, !Task.isCancelled else { return }
                self.crashRestartTask = nil
                self.onServerRestarted?(info)
            } catch is CancellationError {
                return
            } catch {
                guard let self, !self.isIntentionalStop, !Task.isCancelled else { return }
                if self.crashRestartAttempts >= Self.maxCrashRestartAttempts {
                    self.crashRestartTask = nil
                    self.onServerCrashExhausted?(error)
                } else {
                    self.scheduleRetryAfterFailedRestart(error: error)
                }
            }
        }
    }

    private func scheduleRetryAfterFailedRestart(error: Error) {
        guard !isIntentionalStop else { return }
        guard crashRestartAttempts < Self.maxCrashRestartAttempts else {
            crashRestartTask = nil
            onServerCrashExhausted?(error)
            return
        }
        crashRestartAttempts += 1
        let delaySeconds = min(1.0 * pow(2.0, Double(crashRestartAttempts - 1)), 16.0)
        let delayNs = UInt64(delaySeconds * 1_000_000_000.0)
        let savedKey = lastAPIKeyOverride

        // Never cancel crashRestartTask from inside itself; replace it with the next retry task.
        crashRestartTask = Task { @MainActor [weak self] in
            do {
                try await Task.sleep(nanoseconds: delayNs)
                guard let self, !self.isIntentionalStop, !Task.isCancelled else { return }
                let info = try await self.startInternal(
                    apiKey: savedKey,
                    resetCrashCounter: false,
                    fromCrashRestart: true
                )
                guard !self.isIntentionalStop, !Task.isCancelled else { return }
                self.crashRestartTask = nil
                self.onServerRestarted?(info)
            } catch is CancellationError {
                return
            } catch {
                guard let self, !self.isIntentionalStop, !Task.isCancelled else { return }
                self.scheduleRetryAfterFailedRestart(error: error)
            }
        }
    }

    private struct UncheckedProcessBox: @unchecked Sendable {
        let process: Process
    }

    /// Sends SIGTERM to the embedded server process and waits/SIGKILLs off the main actor.
    func stop() {
        isIntentionalStop = true
        crashRestartTask?.cancel()
        crashRestartTask = nil
        currentInfo = nil
        let proc = detachProcessLocked()
        closeStdinPipe()
        closeLogHandle()
        cleanupTempFiles()
        Self.removeLocalServerURLFile()

        if let proc {
            let box = UncheckedProcessBox(process: proc)
            DispatchQueue.global(qos: .utility).async {
                Self.terminateProcessSync(box.process)
            }
        }
    }

    private func cleanupForRestart(fromCrashRestart: Bool) async {
        if !fromCrashRestart {
            crashRestartTask?.cancel()
            crashRestartTask = nil
        }
        currentInfo = nil
        let proc = detachProcessLocked()
        closeStdinPipe()
        closeLogHandle()
        cleanupTempFiles()
        Self.removeLocalServerURLFile()

        if let proc {
            let box = UncheckedProcessBox(process: proc)
            await Task.detached(priority: .utility) {
                Self.terminateProcessSync(box.process)
            }.value
        }
    }

    /// Synchronous stop used only during `applicationWillTerminate` to ensure no orphan survives exit.
    func stopForTermination() {
        isIntentionalStop = true
        crashRestartTask?.cancel()
        crashRestartTask = nil
        currentInfo = nil
        let proc = detachProcessLocked()
        closeStdinPipe()
        closeLogHandle()
        cleanupTempFiles()
        Self.removeLocalServerURLFile()

        if let proc {
            Self.terminateProcessSync(proc)
        }
    }

    private func detachProcessLocked() -> Process? {
        let proc = process
        proc?.terminationHandler = nil
        process = nil
        return proc
    }

    private nonisolated static func terminateProcessSync(_ proc: Process) {
        guard proc.isRunning else { return }
        proc.terminate()
        // A stopping server may spend up to 5 s on its last MEMORY.md update and HTTP shutdown.
        let deadline = ProcessInfo.processInfo.systemUptime + 5.5
        while proc.isRunning && ProcessInfo.processInfo.systemUptime < deadline {
            usleep(25_000)
        }
        if proc.isRunning {
            Darwin.kill(proc.processIdentifier, SIGKILL)
            proc.waitUntilExit()
        }
    }

    // MARK: - Readiness Polling

    private func waitUntilReady(statusURL: URL, process: Process) async throws {
        let deadline = ProcessInfo.processInfo.systemUptime + Self.readinessTimeoutSeconds
        while ProcessInfo.processInfo.systemUptime < deadline {
            if !process.isRunning {
                throw LocalServerError.exitedEarly(process.terminationStatus)
            }
            var req = URLRequest(url: statusURL)
            req.httpMethod = "GET"
            req.cachePolicy = .reloadIgnoringLocalCacheData
            if let (_, response) = try? await urlSession.data(for: req),
               let http = response as? HTTPURLResponse,
               (200..<300).contains(http.statusCode)
            {
                return
            }
            try await Task.sleep(nanoseconds: Self.pollIntervalNanoseconds)
        }
        throw LocalServerError.startupTimeout
    }

    // MARK: - Helpers

    private func cleanupTempFiles() {
        for url in pendingTempFiles {
            try? FileManager.default.removeItem(at: url)
        }
        pendingTempFiles.removeAll()
    }

    private func closeStdinPipe() {
        if let pipe = stdinPipe {
            try? pipe.fileHandleForWriting.close()
            try? pipe.fileHandleForReading.close()
            stdinPipe = nil
        }
    }

    private func closeLogHandle() {
        if let handle = logHandle {
            try? handle.close()
            logHandle = nil
        }
    }

    static var serverDataDirectoryURL: URL {
        // Match cmd/adk-computer-use/main.go's discoverLocalServerURL() lookup order.
        if let raw = ProcessInfo.processInfo.environment["ADK_COMPUTER_USE_DATA_DIR"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           !raw.isEmpty
        {
            return URL(fileURLWithPath: (raw as NSString).expandingTildeInPath, isDirectory: true)
        }
        return FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".local/share/adk-computer-use", isDirectory: true)
    }

    static var localServerURLFile: URL {
        serverDataDirectoryURL.appendingPathComponent("local-server.url", isDirectory: false)
    }

    private nonisolated static func isExistingDirectory(atPath path: String) -> Bool {
        var isDir: ObjCBool = false
        return FileManager.default.fileExists(atPath: path, isDirectory: &isDir) && isDir.boolValue
    }

    private nonisolated static func parseSemverKey(
        _ versionDirName: String
    ) -> (major: Int, minor: Int, patch: Int, isStable: Bool, raw: String) {
        var trimmed = versionDirName.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.hasPrefix("v") || trimmed.hasPrefix("V") {
            trimmed.removeFirst()
        }
        let hasPrerelease: Bool
        let core: Substring
        if let dashIdx = trimmed.firstIndex(of: "-") {
            hasPrerelease = true
            core = trimmed[..<dashIdx]
        } else {
            hasPrerelease = false
            core = trimmed[...]
        }
        let coreWithoutBuild: Substring
        if let plusIdx = core.firstIndex(of: "+") {
            coreWithoutBuild = core[..<plusIdx]
        } else {
            coreWithoutBuild = core
        }
        let rawParts = coreWithoutBuild.split(separator: ".", omittingEmptySubsequences: false)
        guard !rawParts.isEmpty, let major = Int(rawParts[0]) else {
            return (-1, -1, -1, false, versionDirName)
        }
        let minor = rawParts.count > 1 ? (Int(rawParts[1]) ?? -1) : 0
        let patch = rawParts.count > 2 ? (Int(rawParts[2]) ?? -1) : 0
        guard minor >= 0 && patch >= 0 else {
            return (-1, -1, -1, false, versionDirName)
        }
        return (major, minor, patch, !hasPrerelease, versionDirName)
    }

    private nonisolated static func newestNvmNodeBinDirectory(home: String) -> String? {
        let nvmRootURL = URL(fileURLWithPath: "\(home)/.nvm/versions/node", isDirectory: true)
        guard let entries = try? FileManager.default.contentsOfDirectory(
            at: nvmRootURL,
            includingPropertiesForKeys: [.isSymbolicLinkKey, .isDirectoryKey],
            options: [.skipsHiddenFiles]
        ),
              !entries.isEmpty
        else {
            return nil
        }
        var candidates: [(binPath: String, key: (major: Int, minor: Int, patch: Int, isStable: Bool, raw: String))] = []
        for entryURL in entries {
            // Ignore symlinks and non-directories to avoid traversing outside ~/.nvm.
            guard let values = try? entryURL.resourceValues(forKeys: [.isSymbolicLinkKey, .isDirectoryKey]),
                  values.isSymbolicLink != true,
                  values.isDirectory == true
            else {
                continue
            }
            let key = parseSemverKey(entryURL.lastPathComponent)
            guard key.major >= 0 else { continue }
            let binPath = entryURL.appendingPathComponent("bin", isDirectory: true).path
            guard isExistingDirectory(atPath: binPath) else { continue }
            candidates.append((binPath, key))
        }
        let sorted = candidates.sorted { lhs, rhs in
            if lhs.key.major != rhs.key.major { return lhs.key.major > rhs.key.major }
            if lhs.key.minor != rhs.key.minor { return lhs.key.minor > rhs.key.minor }
            if lhs.key.patch != rhs.key.patch { return lhs.key.patch > rhs.key.patch }
            if lhs.key.isStable != rhs.key.isStable { return lhs.key.isStable && !rhs.key.isStable }
            return lhs.key.raw > rhs.key.raw
        }
        return sorted.first?.binPath
    }

    nonisolated static func augmentedChildPATH(
        existing: String?,
        home: String = FileManager.default.homeDirectoryForCurrentUser.path
    ) -> String {
        let prefixDirs = [
            "/opt/homebrew/bin",
            "/opt/homebrew/sbin",
            "/usr/local/bin",
            "\(home)/google-cloud-sdk/bin",
            "/opt/homebrew/share/google-cloud-sdk/bin",
            "/usr/local/share/google-cloud-sdk/bin",
            "/opt/homebrew/Caskroom/google-cloud-sdk/latest/google-cloud-sdk/bin",
            "/usr/local/Caskroom/google-cloud-sdk/latest/google-cloud-sdk/bin",
        ]
        let versionManagerCandidates = [
            "\(home)/.volta/bin",
            "\(home)/.fnm/current/bin",
            "\(home)/.local/share/mise/shims",
            "\(home)/.asdf/shims",
        ]
        var versionManagerDirs = versionManagerCandidates.filter { isExistingDirectory(atPath: $0) }
        if let newestNvmBin = newestNvmNodeBinDirectory(home: home) {
            versionManagerDirs.append(newestNvmBin)
        }
        let existingParts = (existing ?? "/usr/bin:/bin:/usr/sbin:/sbin")
            .split(separator: ":")
            .map(String.init)
            .filter { !$0.isEmpty }
        var seen = Set<String>()
        var merged: [String] = []
        for dir in prefixDirs + versionManagerDirs + existingParts {
            if seen.insert(dir).inserted {
                merged.append(dir)
            }
        }
        return merged.joined(separator: ":")
    }

    private static func writeLocalServerURLFile(_ url: URL) {
        let dir = serverDataDirectoryURL
        try? FileManager.default.createDirectory(
            at: dir,
            withIntermediateDirectories: true,
            attributes: [.posixPermissions: 0o700]
        )
        _ = Darwin.chmod(dir.path, 0o700)
        let path = localServerURLFile.path
        let fd = Darwin.open(path, O_WRONLY | O_CREAT | O_TRUNC | O_NOFOLLOW, S_IRUSR | S_IWUSR)
        guard fd >= 0 else { return }
        defer { Darwin.close(fd) }
        _ = Darwin.fchmod(fd, S_IRUSR | S_IWUSR)
        let data = Data((url.absoluteString + "\n").utf8)
        data.withUnsafeBytes { rawBuf in
            guard let base = rawBuf.baseAddress else { return }
            var total = 0
            while total < data.count {
                let n = Darwin.write(fd, base.advanced(by: total), data.count - total)
                if n <= 0 { break }
                total += n
            }
        }
    }

    private static func removeLocalServerURLFile() {
        try? FileManager.default.removeItem(at: localServerURLFile)
    }

    nonisolated static func isDevModeEnabled(environment: [String: String]) -> Bool {
        guard let normalized = environment["ADK_COMPUTER_USE_DEV"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        else {
            return false
        }
        return normalized == "1" || normalized == "true" || normalized == "yes" || normalized == "on"
    }

    /// Locates the `adk-computer-use-server` binary, preferring the app bundle's own
    /// sealed binary by default so a user-writable binary in `~/.local/share/` can never
    /// silently preempt the signed bundle and inherit TCC permissions. External binaries
    /// are only accepted when their static code signature validates and matches the host
    /// app's signing certificate (or when explicit `ADK_COMPUTER_USE_DEV=1` is set).
    nonisolated static func locateServerBinary(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        bundleURL: URL = Bundle.main.bundleURL,
        executableURL: URL? = Bundle.main.executableURL,
        homeDirectoryURL: URL = FileManager.default.homeDirectoryForCurrentUser,
        isExecutable: (URL) -> Bool = { FileManager.default.isExecutableFile(atPath: $0.path) },
        verifyExternalSignature: (URL) -> Bool = { LocalServerManager.verifyExternalServerBinarySignature(at: $0) }
    ) throws -> URL {
        let devMode = isDevModeEnabled(environment: environment)
        var searched: [String] = []

        var overrideCandidate: URL?
        if let rawDir = environment["ADK_COMPUTER_USE_SERVER_DIR"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           !rawDir.isEmpty
        {
            let expanded = (rawDir as NSString).expandingTildeInPath
            overrideCandidate = URL(fileURLWithPath: expanded, isDirectory: true)
                .appendingPathComponent("adk-computer-use-server")
        }

        // Explicit dev override (`ADK_COMPUTER_USE_DEV=1` + `ADK_COMPUTER_USE_SERVER_DIR`).
        if devMode, let overrideURL = overrideCandidate {
            searched.append(overrideURL.path)
            if isExecutable(overrideURL) {
                return overrideURL
            }
        }

        // Primary: bundled binary sealed inside adk-computer-use.app.
        var bundledCandidates: [URL] = [
            bundleURL.appendingPathComponent("Contents/MacOS/adk-computer-use-server")
        ]
        if let execDir = executableURL?.deletingLastPathComponent() {
            let sibling = execDir.appendingPathComponent("adk-computer-use-server")
            if sibling.standardizedFileURL.path != bundledCandidates[0].standardizedFileURL.path {
                bundledCandidates.append(sibling)
            }
        }
        for candidate in bundledCandidates {
            searched.append(candidate.path)
            if isExecutable(candidate) {
                return candidate
            }
        }

        // Secondary fallback: external server binary (e.g. `build-app.sh` signed binary),
        // strictly gated on valid code signature matching the host app's certificate.
        var externalCandidates: [URL] = []
        if !devMode, let overrideURL = overrideCandidate {
            externalCandidates.append(overrideURL)
        }
        externalCandidates.append(
            homeDirectoryURL.appendingPathComponent(".local/share/adk-computer-use/adk-computer-use-server")
        )

        var firstSignatureMismatchPath: String?
        for candidate in externalCandidates {
            searched.append(candidate.path)
            guard isExecutable(candidate) else { continue }
            if verifyExternalSignature(candidate) || devMode {
                return candidate
            }
            if firstSignatureMismatchPath == nil {
                firstSignatureMismatchPath = candidate.path
            }
            NSLog(
                "[adk-computer-use-mac] Refusing unverified external server binary at %@",
                candidate.path
            )
        }

        if let mismatchPath = firstSignatureMismatchPath {
            throw LocalServerError.signatureMismatch(mismatchPath)
        }
        throw LocalServerError.binaryNotFound(searched)
    }

    enum HostSigningState: Equatable, Sendable {
        case signedWithCertificate(Data)
        case adhocOrUnsigned
        case invalidSignature
    }

    /// Pure certificate-matching policy for external server binaries (exposed for unit tests).
    /// - Signed host (`.signedWithCertificate`): external binary MUST carry the exact same
    ///   validated leaf certificate.
    /// - Truly unsigned or valid ad-hoc host (`.adhocOrUnsigned`, e.g. `--no-codesign` /
    ///   `swift run`): returns `true` so callers that already verified file/parent ownership
    ///   and non-symlink permissions can run cleanly.
    /// - Damaged/invalid host signature (`.invalidSignature`): fails closed (`false`).
    nonisolated static func matchesExternalSigningPolicy(
        hostState: HostSigningState,
        candidateLeafCert: Data?
    ) -> Bool {
        switch hostState {
        case .signedWithCertificate(let hostLeafCert):
            guard let candidateLeafCert else {
                return false
            }
            return hostLeafCert == candidateLeafCert
        case .adhocOrUnsigned:
            return true
        case .invalidSignature:
            return false
        }
    }

    /// Verifies that an external server binary is a non-symlink regular file owned by
    /// the current user or root with safe permissions, and enforces code-signature matching
    /// against the host app (allowing truly ad-hoc/unsigned dev builds with a warning,
    /// while failing closed if the host app's signature is damaged or invalid).
    nonisolated static func verifyExternalServerBinarySignature(at url: URL) -> Bool {
        var st = Darwin.stat()
        guard Darwin.lstat(url.path, &st) == 0 else { return false }
        guard (st.st_mode & S_IFMT) == S_IFREG else { return false }
        guard st.st_uid == Darwin.getuid() || st.st_uid == 0 else { return false }
        guard (st.st_mode & (S_IWGRP | S_IWOTH)) == 0 else { return false }

        var parentSt = Darwin.stat()
        let parentPath = url.deletingLastPathComponent().path
        guard Darwin.lstat(parentPath, &parentSt) == 0,
              (parentSt.st_mode & S_IFMT) == S_IFDIR,
              (parentSt.st_uid == Darwin.getuid() || parentSt.st_uid == 0),
              (parentSt.st_mode & (S_IWGRP | S_IWOTH)) == 0
        else {
            return false
        }

        let hostState = inspectHostAppSigningState()
        switch hostState {
        case .adhocOrUnsigned:
            NSLog(
                "[adk-computer-use-mac] Host app is ad-hoc/unsigned; allowing owner-verified external server binary at %@",
                url.path
            )
            return true
        case .invalidSignature:
            NSLog(
                "[adk-computer-use-mac] Host app code signature failed validation; refusing external server binary at %@",
                url.path
            )
            return false
        case .signedWithCertificate:
            let candidateLeafCert = extractValidatedLeafCertificate(at: url)
            return matchesExternalSigningPolicy(
                hostState: hostState,
                candidateLeafCert: candidateLeafCert
            )
        }
    }

    private nonisolated static func extractValidatedLeafCertificate(from staticCode: SecStaticCode) -> Data? {
        guard SecStaticCodeCheckValidity(staticCode, SecCSFlags(), nil) == errSecSuccess else {
            return nil
        }
        var infoDict: CFDictionary?
        let status = SecCodeCopySigningInformation(
            staticCode,
            SecCSFlags(rawValue: kSecCSSigningInformation),
            &infoDict
        )
        guard status == errSecSuccess,
              let info = infoDict as? [String: Any],
              let certs = info[kSecCodeInfoCertificates as String] as? [SecCertificate],
              let leaf = certs.first
        else {
            return nil
        }
        let data = SecCertificateCopyData(leaf) as Data
        return data.isEmpty ? nil : data
    }

    private nonisolated static func inspectHostAppSigningState() -> HostSigningState {
        var selfCode: SecCode?
        guard SecCodeCopySelf(SecCSFlags(), &selfCode) == errSecSuccess,
              let code = selfCode
        else {
            return .invalidSignature
        }
        var selfStatic: SecStaticCode?
        guard SecCodeCopyStaticCode(code, SecCSFlags(), &selfStatic) == errSecSuccess,
              let staticCode = selfStatic
        else {
            return .invalidSignature
        }
        // Inspect signing info BEFORE SecStaticCodeCheckValidity because Apple-silicon
        // `--no-codesign` linker-signed .app bundles are ad-hoc yet return
        // errSecCSResourcesNotFound (-67056) on full static validity checks.
        var infoDict: CFDictionary?
        let infoStatus = SecCodeCopySigningInformation(
            staticCode,
            SecCSFlags(rawValue: kSecCSSigningInformation),
            &infoDict
        )
        if infoStatus == errSecCSUnsigned {
            return .adhocOrUnsigned
        }
        guard infoStatus == errSecSuccess,
              let info = infoDict as? [String: Any]
        else {
            return .invalidSignature
        }
        guard let identifier = info[kSecCodeInfoIdentifier as String] as? String,
              !identifier.isEmpty
        else {
            return .adhocOrUnsigned
        }
        if let rawFlags = (info[kSecCodeInfoFlags as String] as? NSNumber)?.uint32Value {
            let sigFlags = SecCodeSignatureFlags(rawValue: rawFlags)
            if sigFlags.contains(.adhoc) {
                return .adhocOrUnsigned
            }
        }
        // Certificate-signed host: require full static code validity and a leaf certificate.
        guard SecStaticCodeCheckValidity(staticCode, SecCSFlags(), nil) == errSecSuccess,
              let certs = info[kSecCodeInfoCertificates as String] as? [SecCertificate],
              let leaf = certs.first
        else {
            return .invalidSignature
        }
        let data = SecCertificateCopyData(leaf) as Data
        return data.isEmpty ? .invalidSignature : .signedWithCertificate(data)
    }

    private nonisolated static func extractValidatedLeafCertificate(at url: URL) -> Data? {
        var candidateCode: SecStaticCode?
        guard SecStaticCodeCreateWithPath(url as CFURL, SecCSFlags(), &candidateCode) == errSecSuccess,
              let staticCode = candidateCode
        else {
            return nil
        }
        return extractValidatedLeafCertificate(from: staticCode)
    }

    static func pickFreeLoopbackPort() throws -> UInt16 {
        let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else {
            throw LocalServerError.portAllocationFailed(errno)
        }
        defer { Darwin.close(fd) }

        var reuse: Int32 = 1
        _ = withUnsafePointer(to: &reuse) { ptr in
            Darwin.setsockopt(
                fd,
                SOL_SOCKET,
                SO_REUSEADDR,
                ptr,
                socklen_t(MemoryLayout<Int32>.size)
            )
        }

        var addr = sockaddr_in()
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = 0
        addr.sin_addr = in_addr(s_addr: UInt32(INADDR_LOOPBACK).bigEndian)

        let bindRes = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                Darwin.bind(fd, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        guard bindRes == 0 else {
            throw LocalServerError.portAllocationFailed(errno)
        }

        var boundAddr = sockaddr_in()
        var addrLen = socklen_t(MemoryLayout<sockaddr_in>.size)
        let nameRes = withUnsafeMutablePointer(to: &boundAddr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                Darwin.getsockname(fd, sa, &addrLen)
            }
        }
        guard nameRes == 0 else {
            throw LocalServerError.portAllocationFailed(errno)
        }

        let port = UInt16(bigEndian: boundAddr.sin_port)
        guard port > 0 else {
            throw LocalServerError.portAllocationFailed(0)
        }
        return port
    }

    static func generateRandomHexSecret(byteCount: Int = 32) throws -> String {
        var bytes = [UInt8](repeating: 0, count: byteCount)
        let status = SecRandomCopyBytes(kSecRandomDefault, byteCount, &bytes)
        guard status == errSecSuccess else {
            throw LocalServerError.randomGenerationFailed(status)
        }
        return bytes.map { String(format: "%02x", $0) }.joined()
    }

    static func writeSecureTempFile(prefix: String, contents: String) throws -> URL {
        let dir = FileManager.default.temporaryDirectory
        let url = dir.appendingPathComponent("\(prefix)-\(UUID().uuidString).tmp")
        let fd = Darwin.open(url.path, O_WRONLY | O_CREAT | O_EXCL, S_IRUSR | S_IWUSR)
        guard fd >= 0 else {
            throw LocalServerError.tempFileFailed(errno)
        }
        defer { Darwin.close(fd) }

        let data = Data(contents.utf8)
        let written: Int = data.withUnsafeBytes { rawBuf in
            guard let base = rawBuf.baseAddress else { return 0 }
            var total = 0
            while total < data.count {
                let n = Darwin.write(fd, base.advanced(by: total), data.count - total)
                if n <= 0 {
                    return -1
                }
                total += n
            }
            return total
        }
        guard written == data.count else {
            let err = errno
            try? FileManager.default.removeItem(at: url)
            throw LocalServerError.tempFileFailed(err)
        }
        return url
    }

    static func shouldRecordSession(
        environment: [String: String],
        arguments: [String]
    ) -> Bool {
        if arguments.contains("--record-session") {
            return true
        }
        let isTruthy: (String?) -> Bool = { raw in
            guard let normalized = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() else {
                return false
            }
            return normalized == "1" || normalized == "true" || normalized == "yes"
        }
        return isTruthy(environment["ADK_COMPUTER_USE_RECORD_SESSION"])
            || isTruthy(environment["ADK_COMPUTER_USE_DEV"])
    }

    static var serverLogURL: URL {
        serverDataDirectoryURL
            .appendingPathComponent("server.log", isDirectory: false)
    }

    private static func openServerLogHandle(truncate: Bool = false) -> FileHandle? {
        let fm = FileManager.default
        let logURL = serverLogURL
        let logsDir = logURL.deletingLastPathComponent()
        try? fm.createDirectory(
            at: logsDir,
            withIntermediateDirectories: true,
            attributes: [.posixPermissions: 0o700]
        )
        _ = Darwin.chmod(logsDir.path, 0o700)
        // Truncate once per app launch so server.log only contains the current run,
        // while keeping O_APPEND so every Go stderr/stdout write(2) atomically lands
        // at EOF and stays visible to `tail -f` with zero userspace buffering delay.
        var flags = O_WRONLY | O_CREAT | O_APPEND | O_NOFOLLOW
        if truncate {
            flags |= O_TRUNC
        }
        let fd = Darwin.open(
            logURL.path,
            flags,
            S_IRUSR | S_IWUSR
        )
        guard fd >= 0 else {
            return nil
        }
        _ = Darwin.fchmod(fd, S_IRUSR | S_IWUSR)
        return FileHandle(fileDescriptor: fd, closeOnDealloc: true)
    }
}
