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
}

@MainActor
final class SettingsWindowModel: ObservableObject {
    @Published var serverURL: URL
    @Published var apiKeyInput: String = ""
    @Published var hasSavedKey: Bool = false
    @Published var hasEnvKey: Bool = false
    @Published var activeBackend: String? = nil
    @Published var statusMessage: String?
    @Published var isError: Bool = false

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

/// Native `580x680` settings window hosting a local API key bar (`~/.config/adk-computer-use/api_key`)
/// and a locked-down `WKWebView` pointed at `<serverURL>/?view=settings`.
@MainActor
final class SettingsWindowController {
    private let apiKeyStore: APIKeyStore
    private let model: SettingsWindowModel
    private let onAPIKeyUpdated: @MainActor (String?) -> Void
    private var window: NSWindow?
    private var backendFetchTask: Task<Void, Never>?

    init(
        serverURL: URL,
        apiKeyStore: APIKeyStore = APIKeyStore(),
        onAPIKeyUpdated: @escaping @MainActor (String?) -> Void
    ) {
        self.apiKeyStore = apiKeyStore
        self.model = SettingsWindowModel(serverURL: serverURL)
        self.onAPIKeyUpdated = onAPIKeyUpdated
        refreshAPIKeyStatus()
    }

    func updateServerURL(_ url: URL) {
        model.serverURL = url
        refreshBackendStatus()
    }

    func show() {
        refreshAPIKeyStatus()
        if let existing = window {
            existing.makeKeyAndOrderFront(nil)
            NSApp.activate()
            return
        }

        let rootView = SettingsWindowView(
            model: model,
            onSaveKey: { [weak self] rawKey in
                self?.saveAPIKey(rawKey)
            },
            onClearKey: { [weak self] in
                self?.clearAPIKey()
            }
        )
        let hosting = NSHostingController(rootView: rootView)
        let win = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 580, height: 680),
            styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        win.title = "ADK Computer Use Settings"
        win.titlebarAppearsTransparent = true
        win.minSize = NSSize(width: 520, height: 540)
        win.isReleasedWhenClosed = false
        win.contentViewController = hosting
        win.center()
        win.makeKeyAndOrderFront(nil)
        NSApp.activate()
        self.window = win
    }

    func close() {
        backendFetchTask?.cancel()
        backendFetchTask = nil
        window?.close()
        window = nil
    }

    private func refreshAPIKeyStatus() {
        model.hasSavedKey = (apiKeyStore.loadFromFile() != nil)
        model.hasEnvKey = (apiKeyStore.environmentAPIKey() != nil)
        if let envBackend = Self.explicitEnvBackend() {
            model.activeBackend = envBackend
        }
        refreshBackendStatus()
    }

    private static func explicitEnvBackend(
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) -> String? {
        let backendEnv = environment["ADK_COMPUTER_USE_BACKEND"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased() ?? ""
        if backendEnv == "vertex" || backendEnv == "aistudio" {
            return backendEnv
        }
        switch environment["GOOGLE_GENAI_USE_VERTEXAI"]?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
        {
        case "1", "true", "yes":
            return "vertex"
        default:
            return nil
        }
    }

    private func refreshBackendStatus() {
        backendFetchTask?.cancel()
        var components = URLComponents(url: model.serverURL, resolvingAgainstBaseURL: false)
        components?.path = "/api/status"
        components?.query = nil
        guard let statusURL = components?.url else { return }
        let targetServerURL = model.serverURL
        backendFetchTask = Task { [weak self] in
            var req = URLRequest(url: statusURL)
            req.timeoutInterval = 2.0
            guard let (data, resp) = try? await URLSession.shared.data(for: req),
                  !Task.isCancelled,
                  let http = resp as? HTTPURLResponse,
                  http.statusCode == 200,
                  let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
                  let rawBackend = obj["backend"] as? String
            else {
                return
            }
            let backend = rawBackend.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            guard backend == "vertex" || backend == "aistudio" || backend == "unconfigured" else {
                return
            }
            guard let self, self.model.serverURL == targetServerURL else { return }
            self.model.activeBackend = backend
        }
    }

    private func saveAPIKey(_ rawKey: String) {
        let trimmed = rawKey.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            model.statusMessage = "Enter a valid Google AI Studio API key."
            model.isError = true
            return
        }
        do {
            try apiKeyStore.saveToFile(trimmed)
            model.apiKeyInput = ""
            model.hasSavedKey = true
            model.statusMessage = "Saved to ~/.config/adk-computer-use/api_key (0600)."
            model.isError = false
            onAPIKeyUpdated(trimmed)
            refreshBackendStatus()
        } catch {
            model.statusMessage = error.localizedDescription
            model.isError = true
        }
    }

    private func clearAPIKey() {
        do {
            try apiKeyStore.deleteFile()
            model.apiKeyInput = ""
            model.hasSavedKey = false
            model.statusMessage = "Removed saved key."
            model.isError = false
            onAPIKeyUpdated(apiKeyStore.resolveAPIKey())
            refreshBackendStatus()
        } catch {
            model.statusMessage = error.localizedDescription
            model.isError = true
        }
    }
}

private struct SettingsWindowView: View {
    @ObservedObject var model: SettingsWindowModel
    let onSaveKey: @MainActor (String) -> Void
    let onClearKey: @MainActor () -> Void

    var body: some View {
        VStack(spacing: 0) {
            VStack(alignment: .leading, spacing: 8) {
                HStack(spacing: 8) {
                    Text("Google AI Studio API Key")
                        .font(.system(size: 12, weight: .semibold))
                    Spacer()
                    statusPill
                }

                HStack(spacing: 8) {
                    SecureField(
                        model.hasSavedKey ? "Key saved in ~/.config/adk-computer-use/api_key (enter to replace)" : "AIza...",
                        text: $model.apiKeyInput
                    )
                    .textFieldStyle(.roundedBorder)
                    .onSubmit {
                        onSaveKey(model.apiKeyInput)
                    }

                    Button("Save") {
                        onSaveKey(model.apiKeyInput)
                    }
                    .buttonStyle(.borderedProminent)
                    .disabled(model.apiKeyInput.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)

                    if model.hasSavedKey {
                        Button("Clear") {
                            onClearKey()
                        }
                        .buttonStyle(.bordered)
                    }
                }

                if let msg = model.statusMessage {
                    Text(msg)
                        .font(.system(size: 11))
                        .foregroundStyle(model.isError ? .red : .secondary)
                }
            }
            .padding(.horizontal, 16)
            .padding(.top, 36)
            .padding(.bottom, 12)
            .background(.bar)

            Divider()

            SettingsWebViewRepresentable(
                serverURL: model.serverURL,
                settingsURL: model.settingsURL
            )
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        .frame(minWidth: 520, minHeight: 540)
    }

    @ViewBuilder
    private var statusPill: some View {
        if model.activeBackend == "vertex" {
            Text("Using Vertex AI")
                .font(.system(size: 11, weight: .medium))
                .foregroundStyle(.blue)
        } else if model.hasSavedKey {
            Text("AI Studio · Saved (0600)")
                .font(.system(size: 11, weight: .medium))
                .foregroundStyle(.green)
        } else if model.hasEnvKey {
            Text("AI Studio · Environment")
                .font(.system(size: 11, weight: .medium))
                .foregroundStyle(.blue)
        } else if model.activeBackend == "aistudio" {
            Text("AI Studio")
                .font(.system(size: 11, weight: .medium))
                .foregroundStyle(.green)
        } else {
            Text("Not Configured")
                .font(.system(size: 11, weight: .medium))
                .foregroundStyle(.orange)
        }
    }
}

private struct SettingsWebViewRepresentable: NSViewRepresentable {
    let serverURL: URL
    let settingsURL: URL

    @MainActor
    final class Coordinator {
        var policy: SettingsWebPolicyDelegate?
        var loadedURL: URL?
    }

    func makeCoordinator() -> Coordinator {
        Coordinator()
    }

    func makeNSView(context: Context) -> WKWebView {
        let policy = SettingsWebPolicyDelegate(serverURL: serverURL)
        context.coordinator.policy = policy

        let config = WKWebViewConfiguration()
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        config.defaultWebpagePreferences.allowsContentJavaScript = true

        let webView = WKWebView(frame: .zero, configuration: config)
        webView.navigationDelegate = policy
        webView.uiDelegate = policy

        context.coordinator.loadedURL = settingsURL
        webView.load(URLRequest(url: settingsURL))
        return webView
    }

    func updateNSView(_ webView: WKWebView, context: Context) {
        context.coordinator.policy?.updateServerURL(serverURL)
        if context.coordinator.loadedURL != settingsURL {
            context.coordinator.loadedURL = settingsURL
            webView.load(URLRequest(url: settingsURL))
        }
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

// MARK: - First-Launch Native API Key Prompt

/// Sleek native SwiftUI prompt shown on first launch when no `GEMINI_API_KEY`
/// is present in `~/.config/adk-computer-use/api_key` or process environment.
@MainActor
final class APIKeyPromptController: NSObject, NSWindowDelegate {
    static let aiStudioAPIKeyURL = URL(string: "https://aistudio.google.com/apikey")!

    private let apiKeyStore: APIKeyStore
    private var model: APIKeyPromptModel?
    private var window: NSWindow?
    private var completion: (@MainActor (String?) -> Void)?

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

    func show(onComplete: @escaping @MainActor (String?) -> Void) {
        self.completion = onComplete
        if let existing = window {
            existing.makeKeyAndOrderFront(nil)
            NSApp.activate()
            return
        }

        let promptModel = APIKeyPromptModel()
        self.model = promptModel
        let view = APIKeyPromptView(
            model: promptModel,
            onOpenAIStudio: {
                NSWorkspace.shared.open(Self.aiStudioAPIKeyURL)
            },
            onSave: { [weak self] key in
                guard let self else { return nil }
                do {
                    try self.apiKeyStore.saveToFile(key)
                    self.finish(with: key)
                    return nil
                } catch {
                    return error.localizedDescription
                }
            },
            onLater: { [weak self] in
                self?.finish(with: nil)
            }
        )
        let hosting = NSHostingController(rootView: view)
        let win = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 460, height: 300),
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

    private func finish(with key: String?) {
        let handler = completion
        completion = nil
        window?.delegate = nil
        window?.close()
        window = nil
        model = nil
        handler?(key)
    }

    func windowWillClose(_ notification: Notification) {
        let handler = completion
        completion = nil
        window?.delegate = nil
        window = nil
        model = nil
        handler?(nil)
    }
}

// Avoids @State (SwiftUIMacros plugin is missing in standalone Command Line Tools on newer macOS SDKs).
@MainActor
private final class APIKeyPromptModel: ObservableObject {
    @Published var apiKey: String = ""
    @Published var errorMessage: String?
}

private struct APIKeyPromptView: View {
    @ObservedObject var model: APIKeyPromptModel

    let onOpenAIStudio: @MainActor () -> Void
    let onSave: @MainActor (String) -> String?
    let onLater: @MainActor () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            HStack(spacing: 14) {
                LuminousOrbBadge(size: 40)
                VStack(alignment: .leading, spacing: 3) {
                    Text("Welcome to ADK Computer Use")
                        .font(.system(size: 18, weight: .semibold))
                    Text("Connect your Google AI Studio key to get started.")
                        .font(.system(size: 12.5))
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }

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
                .disabled(model.apiKey.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .padding(.horizontal, 24)
        .padding(.top, 38)
        .padding(.bottom, 22)
        .frame(width: 460, height: 300)
    }

    private func submit() {
        let trimmed = model.apiKey.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            model.errorMessage = "Please enter an API key."
            return
        }
        model.errorMessage = onSave(trimmed)
    }
}
