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

import AppKit
import Foundation
import SwiftUI
import WebKit

/// Strict WebKit policy allowing ONLY the configured server origin and root settings page.
/// Blocks `window.open`, file URLs, cross-origin navigations, and downloads.
@MainActor
final class SettingsWebPolicyDelegate: NSObject, WKNavigationDelegate, WKUIDelegate {
    private var allowedScheme: String
    private var allowedHost: String
    private var allowedPort: Int
    var onWebContentUnavailable: (@MainActor (WKWebView) -> Void)?

    init(serverURL: URL) {
        let scheme = (serverURL.scheme ?? "http").lowercased()
        self.allowedScheme = scheme
        self.allowedHost = (serverURL.host ?? "127.0.0.1").lowercased()
        self.allowedPort = serverURL.port ?? (scheme == "https" ? 443 : 80)
        super.init()
    }

    func updateServerURL(_ serverURL: URL) {
        let scheme = (serverURL.scheme ?? "http").lowercased()
        self.allowedScheme = scheme
        self.allowedHost = (serverURL.host ?? "127.0.0.1").lowercased()
        self.allowedPort = serverURL.port ?? (scheme == "https" ? 443 : 80)
    }

    func isAllowedURL(_ url: URL) -> Bool {
        guard let scheme = url.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              scheme == allowedScheme,
              let host = url.host?.lowercased(),
              host == allowedHost
        else {
            return false
        }
        let port = url.port ?? (scheme == "https" ? 443 : 80)
        guard port == allowedPort else { return false }
        let p = url.path
        return p.isEmpty || p == "/" || p == "/index.html"
    }

    func webView(
        _ webView: WKWebView,
        decidePolicyFor navigationAction: WKNavigationAction,
        decisionHandler: @escaping (WKNavigationActionPolicy) -> Void
    ) {
        guard navigationAction.targetFrame != nil,
              !navigationAction.shouldPerformDownload,
              let url = navigationAction.request.url,
              isAllowedURL(url)
        else {
            decisionHandler(.cancel)
            return
        }
        decisionHandler(.allow)
    }

    func webView(
        _ webView: WKWebView,
        decidePolicyFor navigationResponse: WKNavigationResponse,
        decisionHandler: @escaping (WKNavigationResponsePolicy) -> Void
    ) {
        guard navigationResponse.canShowMIMEType,
              let url = navigationResponse.response.url,
              isAllowedURL(url)
        else {
            decisionHandler(.cancel)
            return
        }
        if let httpResponse = navigationResponse.response as? HTTPURLResponse,
           let disposition = httpResponse.value(forHTTPHeaderField: "Content-Disposition")?.lowercased(),
           disposition.contains("attachment")
        {
            decisionHandler(.cancel)
            return
        }
        decisionHandler(.allow)
    }

    func webView(
        _ webView: WKWebView,
        createWebViewWith configuration: WKWebViewConfiguration,
        for navigationAction: WKNavigationAction,
        windowFeatures: WKWindowFeatures
    ) -> WKWebView? {
        return nil
    }

    func webView(
        _ webView: WKWebView,
        runOpenPanelWith parameters: WKOpenPanelParameters,
        initiatedByFrame frame: WKFrameInfo,
        completionHandler: @escaping ([URL]?) -> Void
    ) {
        completionHandler(nil)
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        onWebContentUnavailable?(webView)
    }

    func webView(
        _ webView: WKWebView,
        didFailProvisionalNavigation navigation: WKNavigation!,
        withError error: Error
    ) {
        let nsErr = error as NSError
        if nsErr.domain == NSURLErrorDomain && nsErr.code == NSURLErrorCancelled {
            return
        }
        onWebContentUnavailable?(webView)
    }
}

@MainActor
final class SettingsWindowModel: ObservableObject {
    @Published var serverURL: URL

    init(serverURL: URL) {
        self.serverURL = serverURL
    }

    var settingsURL: URL {
        var components = URLComponents(url: serverURL, resolvingAgainstBaseURL: false)
        components?.path = "/"
        components?.queryItems = [URLQueryItem(name: "view", value: "settings")]
        return components?.url ?? serverURL
    }
}

/// Native `580x680` settings window hosting a locked-down `WKWebView` pointed at
/// `<serverURL>/?view=settings`, which provides unified Model backend (Auto / AI Studio /
/// Vertex AI), API key, and desktop settings controls.
@MainActor
final class SettingsWindowController {
    private let model: SettingsWindowModel
    private let onShowFloatingBar: (@MainActor () -> Void)?
    private var window: NSWindow?

    init(
        serverURL: URL,
        onShowFloatingBar: (@MainActor () -> Void)? = nil
    ) {
        self.model = SettingsWindowModel(serverURL: serverURL)
        self.onShowFloatingBar = onShowFloatingBar
    }

    func updateServerURL(_ url: URL) {
        model.serverURL = url
    }

    func show() {
        if let existing = window {
            existing.makeKeyAndOrderFront(nil)
            NSApp.activate()
            return
        }

        let rootView = SettingsWindowView(
            model: model,
            onShowFloatingBar: onShowFloatingBar
        )
        let hosting = NSHostingController(rootView: rootView)
        let win = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 580, height: 680),
            styleMask: [.titled, .closable, .miniaturizable, .resizable],
            backing: .buffered,
            defer: false
        )
        win.title = "ADK Computer Use Settings"
        win.minSize = NSSize(width: 520, height: 540)
        win.isReleasedWhenClosed = false
        win.contentViewController = hosting
        win.center()
        win.makeKeyAndOrderFront(nil)
        NSApp.activate()
        self.window = win
    }

    func close() {
        window?.close()
        window = nil
    }
}

private struct SettingsWindowView: View {
    @ObservedObject var model: SettingsWindowModel
    let onShowFloatingBar: (@MainActor () -> Void)?

    var body: some View {
        VStack(spacing: 0) {
            if let onShowFloatingBar {
                HStack {
                    Spacer()
                    Button("Show Floating Bar") {
                        onShowFloatingBar()
                    }
                    .controlSize(.small)
                    .buttonStyle(.bordered)
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 8)
                .background(.bar)
                Divider()
            }

            SettingsWebViewRepresentable(
                serverURL: model.serverURL,
                settingsURL: model.settingsURL
            )
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        .frame(minWidth: 520, minHeight: 540)
    }
}

private struct SettingsWebViewRepresentable: NSViewRepresentable {
    let serverURL: URL
    let settingsURL: URL

    @MainActor
    final class Coordinator: NSObject {
        var policy: SettingsWebPolicyDelegate?
        var loadedURL: URL?
        var reloadWorkItem: DispatchWorkItem?
        weak var webView: WKWebView?

        func handleWebUnavailable(_ targetWebView: WKWebView) {
            reloadWorkItem?.cancel()
            guard let url = loadedURL else { return }
            let work = DispatchWorkItem { [weak self, weak targetWebView] in
                Task { @MainActor [weak self, weak targetWebView] in
                    guard let self, let targetWebView, self.loadedURL == url else { return }
                    self.reloadWorkItem = nil
                    targetWebView.load(URLRequest(url: url))
                }
            }
            reloadWorkItem = work
            DispatchQueue.main.asyncAfter(deadline: .now() + 1.0, execute: work)
        }
    }

    func makeCoordinator() -> Coordinator {
        Coordinator()
    }

    func makeNSView(context: Context) -> WKWebView {
        let policy = SettingsWebPolicyDelegate(serverURL: serverURL)
        let coordinator = context.coordinator
        policy.onWebContentUnavailable = { [weak coordinator] view in
            coordinator?.handleWebUnavailable(view)
        }
        coordinator.policy = policy

        let config = WKWebViewConfiguration()
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        config.defaultWebpagePreferences.allowsContentJavaScript = true

        let webView = WKWebView(frame: .zero, configuration: config)
        webView.navigationDelegate = policy
        webView.uiDelegate = policy
        coordinator.webView = webView

        coordinator.loadedURL = settingsURL
        webView.load(URLRequest(url: settingsURL))
        return webView
    }

    func updateNSView(_ webView: WKWebView, context: Context) {
        let coordinator = context.coordinator
        coordinator.policy?.updateServerURL(serverURL)
        coordinator.webView = webView

        if coordinator.loadedURL != settingsURL {
            coordinator.reloadWorkItem?.cancel()
            coordinator.reloadWorkItem = nil
            coordinator.loadedURL = settingsURL
            webView.load(URLRequest(url: settingsURL))
        }
    }

    static func dismantleNSView(_ nsView: WKWebView, coordinator: Coordinator) {
        coordinator.reloadWorkItem?.cancel()
        coordinator.reloadWorkItem = nil
        nsView.navigationDelegate = nil
        nsView.uiDelegate = nil
        coordinator.webView = nil
    }
}

// MARK: - Shared Luminous Sapphire Orb Badge

/// Crisp vector-rendered luminous blue glass orb matching `ComputerUseOrb.svelte`,
/// shared across onboarding headers.
struct LuminousOrbBadge: View {
    let size: CGFloat

    init(size: CGFloat = 38) {
        self.size = size
    }

    var body: some View {
        ZStack {
            // Soft outer sapphire halo.
            Circle()
                .fill(
                    RadialGradient(
                        colors: [
                            Color(red: 0.231, green: 0.510, blue: 0.965).opacity(0.55),
                            Color(red: 0.231, green: 0.510, blue: 0.965).opacity(0.0),
                        ],
                        center: .center,
                        startRadius: size * 0.22,
                        endRadius: size * 0.62
                    )
                )
                .frame(width: size * 1.24, height: size * 1.24)

            // Glass sapphire sphere body.
            Circle()
                .fill(
                    RadialGradient(
                        stops: [
                            .init(color: Color(red: 0.902, green: 0.941, blue: 1.000), location: 0.0),
                            .init(color: Color(red: 0.431, green: 0.635, blue: 1.000), location: 0.22),
                            .init(color: Color(red: 0.102, green: 0.337, blue: 1.000), location: 0.58),
                            .init(color: Color(red: 0.039, green: 0.110, blue: 0.361), location: 1.0),
                        ],
                        center: UnitPoint(x: 0.34, y: 0.28),
                        startRadius: 0,
                        endRadius: size * 0.72
                    )
                )
                .frame(width: size, height: size)
                .overlay(
                    // Bottom-right refracted caustic glow.
                    Circle()
                        .fill(
                            RadialGradient(
                                colors: [
                                    Color(red: 0.553, green: 0.722, blue: 1.000).opacity(0.82),
                                    Color(red: 0.553, green: 0.722, blue: 1.000).opacity(0.0),
                                ],
                                center: UnitPoint(x: 0.64, y: 0.88),
                                startRadius: 0,
                                endRadius: size * 0.44
                            )
                        )
                )
                .overlay(
                    // Glass rim bevel.
                    Circle()
                        .strokeBorder(
                            LinearGradient(
                                colors: [
                                    Color.white.opacity(0.62),
                                    Color.white.opacity(0.08),
                                    Color(red: 0.553, green: 0.722, blue: 1.000).opacity(0.36),
                                ],
                                startPoint: .top,
                                endPoint: .bottom
                            ),
                            lineWidth: 1.0
                        )
                )
                .overlay(
                    // Crisp top-left specular sheen.
                    Ellipse()
                        .fill(
                            RadialGradient(
                                colors: [Color.white.opacity(0.95), Color.white.opacity(0.0)],
                                center: .center,
                                startRadius: 0,
                                endRadius: size * 0.20
                            )
                        )
                        .frame(width: size * 0.34, height: size * 0.18)
                        .rotationEffect(.degrees(-28))
                        .offset(x: -size * 0.17, y: -size * 0.23)
                )
                .clipShape(Circle())
        }
        .frame(width: size, height: size)
    }
}

// MARK: - First-Launch Native Backend Setup Prompt

enum SetupBackendChoice: String, CaseIterable, Sendable, Equatable {
    case aiStudio = "aistudio"
    case vertexAI = "vertex"
}

enum SetupPromptResult: Sendable, Equatable {
    case aiStudio(apiKey: String)
    case vertexAI(project: String, location: String)
    case skipped
}

/// Detects local Google Cloud ADC and default project from environment variables or
/// `~/.config/gcloud` without spawning a subprocess.
struct VertexADCEnvironment: Sendable, Equatable {
    let hasADC: Bool
    let defaultProject: String?

    var preferredInitialBackend: SetupBackendChoice {
        (hasADC && defaultProject != nil) ? .vertexAI : .aiStudio
    }

    static func detect(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        homeDirectory: URL = FileManager.default.homeDirectoryForCurrentUser
    ) -> VertexADCEnvironment {
        let fm = FileManager.default
        let isRegularFile: (String) -> Bool = { path in
            var isDir: ObjCBool = false
            return fm.fileExists(atPath: path, isDirectory: &isDir) && !isDir.boolValue
        }

        let gcloudDir: URL = {
            if let raw = environment["CLOUDSDK_CONFIG"]?.trimmingCharacters(in: .whitespacesAndNewlines),
               !raw.isEmpty
            {
                return URL(fileURLWithPath: (raw as NSString).expandingTildeInPath, isDirectory: true)
            }
            return homeDirectory.appendingPathComponent(".config/gcloud", isDirectory: true)
        }()

        let adcPath: String = {
            // Match cloud.google.com/go/auth: raw GOOGLE_APPLICATION_CREDENTIALS, else ~/.config/gcloud.
            if let raw = environment["GOOGLE_APPLICATION_CREDENTIALS"]?.trimmingCharacters(in: .whitespacesAndNewlines),
               !raw.isEmpty
            {
                return raw
            }
            return homeDirectory
                .appendingPathComponent(".config/gcloud/application_default_credentials.json", isDirectory: false)
                .path
        }()
        let hasADC = isRegularFile(adcPath)

        let envProject: String? = ["ADK_COMPUTER_USE_PROJECT", "GOOGLE_CLOUD_PROJECT", "CLOUDSDK_CORE_PROJECT"]
            .compactMap { key -> String? in
                guard let v = environment[key]?.trimmingCharacters(in: .whitespacesAndNewlines), !v.isEmpty else {
                    return nil
                }
                return v
            }
            .first

        let defaultProject: String? = envProject ?? readGcloudDefaultProject(gcloudDir: gcloudDir)
        return VertexADCEnvironment(hasADC: hasADC, defaultProject: defaultProject)
    }

    static func readGcloudDefaultProject(gcloudDir: URL) -> String? {
        let activeConfigURL = gcloudDir.appendingPathComponent("active_config", isDirectory: false)
        var configName = "default"
        if let raw = try? String(contentsOf: activeConfigURL, encoding: .utf8) {
            let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if isValidGcloudConfigName(trimmed) {
                configName = trimmed
            }
        }
        let configURL = gcloudDir
            .appendingPathComponent("configurations", isDirectory: true)
            .appendingPathComponent("config_\(configName)", isDirectory: false)
        guard let contents = try? String(contentsOf: configURL, encoding: .utf8) else {
            return nil
        }
        return parseGcloudCoreProject(from: contents)
    }

    static func isValidGcloudConfigName(_ name: String) -> Bool {
        guard !name.isEmpty, name != ".", name != ".." else { return false }
        return name.unicodeScalars.allSatisfy { scalar in
            let v = scalar.value
            return (v >= 0x30 && v <= 0x39)
                || (v >= 0x41 && v <= 0x5A)
                || (v >= 0x61 && v <= 0x7A)
                || scalar == "-" || scalar == "_" || scalar == "."
        }
    }

    static func isValidProjectID(_ project: String) -> Bool {
        guard !project.isEmpty, !project.contains("..") else { return false }
        return project.unicodeScalars.allSatisfy { scalar in
            let v = scalar.value
            return (v >= 0x30 && v <= 0x39)
                || (v >= 0x41 && v <= 0x5A)
                || (v >= 0x61 && v <= 0x7A)
                || scalar == "-" || scalar == "." || scalar == ":"
        }
    }

    static func parseGcloudCoreProject(from ini: String) -> String? {
        var inCoreSection = false
        for rawLine in ini.components(separatedBy: .newlines) {
            let line = rawLine.trimmingCharacters(in: .whitespacesAndNewlines)
            if line.isEmpty || line.hasPrefix("#") || line.hasPrefix(";") {
                continue
            }
            if line.hasPrefix("[") && line.hasSuffix("]") {
                let section = String(line.dropFirst().dropLast())
                    .trimmingCharacters(in: .whitespacesAndNewlines)
                    .lowercased()
                inCoreSection = (section == "core")
                continue
            }
            guard inCoreSection, let eq = line.firstIndex(of: "=") else {
                continue
            }
            let key = String(line[..<eq]).trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            guard key == "project" else { continue }
            let val = String(line[line.index(after: eq)...]).trimmingCharacters(in: .whitespacesAndNewlines)
            return val.isEmpty ? nil : val
        }
        return nil
    }
}

/// Native SwiftUI setup prompt shown on first launch when no credentials are configured,
/// letting the user connect either Google AI Studio or Vertex AI directly.
@MainActor
final class APIKeyPromptController: NSObject, NSWindowDelegate {
    static let aiStudioAPIKeyURL = URL(string: "https://aistudio.google.com/apikey")!
    static let vertexADCLoginCommand = "gcloud auth application-default login"

    private let apiKeyStore: APIKeyStore
    private var model: APIKeyPromptModel?
    private var window: NSWindow?
    private var completion: (@MainActor (SetupPromptResult) -> Void)?

    init(apiKeyStore: APIKeyStore = APIKeyStore()) {
        self.apiKeyStore = apiKeyStore
        super.init()
    }

    var isVisible: Bool {
        window?.isVisible ?? false
    }

    func bringToFront() {
        window?.makeKeyAndOrderFront(nil)
        NSApp.activate()
    }

    func show(onComplete: @escaping @MainActor (SetupPromptResult) -> Void) {
        self.completion = onComplete
        if let existing = window {
            existing.makeKeyAndOrderFront(nil)
            NSApp.activate()
            return
        }

        let detected = VertexADCEnvironment.detect()
        let promptModel = APIKeyPromptModel(detectedVertex: detected)
        self.model = promptModel
        let view = APIKeyPromptView(
            model: promptModel,
            onOpenAIStudio: {
                NSWorkspace.shared.open(Self.aiStudioAPIKeyURL)
            },
            onCopyADCCommand: {
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(Self.vertexADCLoginCommand, forType: .string)
            },
            onSaveAIStudio: { [weak self] key in
                guard let self else { return nil }
                do {
                    try self.apiKeyStore.saveToFile(key)
                    self.finish(with: .aiStudio(apiKey: key))
                    return nil
                } catch {
                    return error.localizedDescription
                }
            },
            onSaveVertex: { [weak self] project, location in
                guard let self else { return nil }
                self.finish(with: .vertexAI(project: project, location: location))
                return nil
            },
            onLater: { [weak self] in
                self?.finish(with: .skipped)
            }
        )
        let hosting = NSHostingController(rootView: view)
        let win = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 480, height: 388),
            styleMask: [.titled, .closable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        win.title = "ADK Computer Use Setup"
        win.titlebarAppearsTransparent = true
        win.isReleasedWhenClosed = false
        win.delegate = self
        win.contentViewController = hosting
        win.center()
        win.makeKeyAndOrderFront(nil)
        NSApp.activate()
        self.window = win
    }

    func close() {
        completion = nil
        window?.delegate = nil
        window?.close()
        window = nil
        model = nil
    }

    private func finish(with result: SetupPromptResult) {
        let handler = completion
        completion = nil
        window?.delegate = nil
        window?.close()
        window = nil
        model = nil
        handler?(result)
    }

    func windowDidBecomeKey(_ notification: Notification) {
        // Re-check ADC when returning from Terminal after `gcloud auth application-default login`.
        model?.hasVertexADC = VertexADCEnvironment.detect().hasADC
    }

    func windowWillClose(_ notification: Notification) {
        let handler = completion
        completion = nil
        window?.delegate = nil
        window = nil
        model = nil
        handler?(.skipped)
    }
}

// Avoids @State (SwiftUIMacros plugin is missing in standalone Command Line Tools on newer macOS SDKs).
@MainActor
private final class APIKeyPromptModel: ObservableObject {
    @Published var backend: SetupBackendChoice {
        didSet {
            if backend != oldValue {
                errorMessage = nil
            }
        }
    }
    @Published var apiKey: String = ""
    @Published var vertexProject: String
    @Published var vertexLocation: String = "us"
    @Published var hasVertexADC: Bool
    @Published var copiedADCCommand: Bool = false
    @Published var errorMessage: String?

    init(detectedVertex: VertexADCEnvironment) {
        self.backend = detectedVertex.preferredInitialBackend
        self.vertexProject = detectedVertex.defaultProject ?? ""
        self.hasVertexADC = detectedVertex.hasADC
    }
}

private struct APIKeyPromptView: View {
    @ObservedObject var model: APIKeyPromptModel

    let onOpenAIStudio: @MainActor () -> Void
    let onCopyADCCommand: @MainActor () -> Void
    let onSaveAIStudio: @MainActor (String) -> String?
    let onSaveVertex: @MainActor (String, String) -> String?
    let onLater: @MainActor () -> Void

    private var canSubmit: Bool {
        switch model.backend {
        case .aiStudio:
            return !model.apiKey.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        case .vertexAI:
            return !model.vertexProject.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack(spacing: 14) {
                LuminousOrbBadge(size: 40)
                VStack(alignment: .leading, spacing: 3) {
                    Text("Welcome to ADK Computer Use")
                        .font(.system(size: 18, weight: .semibold))
                    Text("Choose how to connect to Gemini.")
                        .font(.system(size: 12.5))
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }

            Picker("Model backend", selection: $model.backend) {
                Text("Google AI Studio").tag(SetupBackendChoice.aiStudio)
                Text("Vertex AI").tag(SetupBackendChoice.vertexAI)
            }
            .pickerStyle(.segmented)
            .labelsHidden()

            if model.backend == .aiStudio {
                Button(action: onOpenAIStudio) {
                    HStack(spacing: 6) {
                        Image(systemName: "sparkles")
                            .font(.system(size: 12, weight: .medium))
                        Text("Get a free key in Google AI Studio →")
                            .font(.system(size: 12.5, weight: .medium))
                    }
                }
                .buttonStyle(.link)

                VStack(alignment: .leading, spacing: 6) {
                    Text("Google AI Studio API Key")
                        .font(.system(size: 12, weight: .medium))
                    SecureField("AIza...", text: $model.apiKey)
                        .textFieldStyle(.roundedBorder)
                        .onSubmit { submit() }
                    Text("Saved locally at ~/.config/adk-computer-use/api_key (0600).")
                        .font(.system(size: 11))
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            } else {
                VStack(alignment: .leading, spacing: 6) {
                    Text("Google Cloud Project ID")
                        .font(.system(size: 12, weight: .medium))
                    TextField("my-gcp-project", text: $model.vertexProject)
                        .textFieldStyle(.roundedBorder)
                        .autocorrectionDisabled(true)
                        .onSubmit { submit() }
                }

                VStack(alignment: .leading, spacing: 6) {
                    HStack {
                        Text("Live Audio Region")
                            .font(.system(size: 12, weight: .medium))
                        Spacer()
                        Picker("Live Audio Region", selection: $model.vertexLocation) {
                            Text("US (us)").tag("us")
                            Text("Europe (eu)").tag("eu")
                        }
                        .pickerStyle(.segmented)
                        .labelsHidden()
                        .frame(width: 190)
                    }
                    Text("Planner and decision gate always use global.")
                        .font(.system(size: 11))
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }

                HStack(spacing: 6) {
                    if model.hasVertexADC {
                        Image(systemName: "checkmark.circle.fill")
                            .font(.system(size: 12))
                            .foregroundStyle(.green)
                        Text("Application Default Credentials detected.")
                            .font(.system(size: 11.5))
                            .foregroundStyle(.secondary)
                    } else {
                        Image(systemName: "exclamationmark.triangle.fill")
                            .font(.system(size: 12))
                            .foregroundStyle(.orange)
                        Text("Run: gcloud auth application-default login")
                            .font(.system(size: 11, design: .monospaced))
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                        Spacer(minLength: 4)
                        Button(model.copiedADCCommand ? "Copied" : "Copy") {
                            onCopyADCCommand()
                            model.copiedADCCommand = true
                        }
                        .controlSize(.small)
                    }
                }
            }

            if let errorMessage = model.errorMessage {
                Text(errorMessage)
                    .font(.system(size: 11.5))
                    .foregroundStyle(.red)
                    .fixedSize(horizontal: false, vertical: true)
            }

            Spacer(minLength: 4)

            HStack {
                Button("Skip for Now") {
                    onLater()
                }
                Spacer()
                Button("Continue") {
                    submit()
                }
                .keyboardShortcut(.defaultAction)
                .buttonStyle(.borderedProminent)
                .disabled(!canSubmit)
            }
        }
        .padding(.horizontal, 24)
        .padding(.top, 38)
        .padding(.bottom, 22)
        .frame(width: 480, height: 388)
    }

    private func submit() {
        switch model.backend {
        case .aiStudio:
            let trimmed = model.apiKey.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else {
                model.errorMessage = "Please enter an API key."
                return
            }
            model.errorMessage = onSaveAIStudio(trimmed)
        case .vertexAI:
            let trimmed = model.vertexProject.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else {
                model.errorMessage = "Please enter a Google Cloud project ID."
                return
            }
            guard VertexADCEnvironment.isValidProjectID(trimmed) else {
                model.errorMessage = "Project ID may only use letters, digits, hyphens, dots, or colons."
                return
            }
            let location = (model.vertexLocation == "eu") ? "eu" : "us"
            model.errorMessage = onSaveVertex(trimmed, location)
        }
    }
}
