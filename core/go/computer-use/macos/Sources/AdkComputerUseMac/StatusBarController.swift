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

enum StatusBarState: Equatable, Sendable {
    case ready
    case listening
    case acting
    case setupRequired

    var headerTitle: String {
        switch self {
        case .ready:
            return "ADK Computer Use · Ready"
        case .listening:
            return "ADK Computer Use · Listening"
        case .acting:
            return "ADK Computer Use · Acting"
        case .setupRequired:
            return "ADK Computer Use · Setup required"
        }
    }
}

struct StatusBarSnapshot: Equatable, Sendable {
    let state: StatusBarState
    let isHudVisible: Bool
    let isVoiceActive: Bool
    let allPermissionsGranted: Bool
    let displayMode: HudDisplayMode
    let actionSpeed: ActionSpeed

    init(
        state: StatusBarState,
        isHudVisible: Bool,
        isVoiceActive: Bool,
        allPermissionsGranted: Bool,
        displayMode: HudDisplayMode = .pill,
        actionSpeed: ActionSpeed = .fast
    ) {
        self.state = state
        self.isHudVisible = isHudVisible
        self.isVoiceActive = isVoiceActive
        self.allPermissionsGranted = allPermissionsGranted
        self.displayMode = displayMode
        self.actionSpeed = actionSpeed
    }
}

/// Native macOS menu bar status item (`NSStatusBar.system`) showing the ADK
/// logo (with vector bot+brackets fallback) and a live status badge dot.
@MainActor
final class StatusBarController: NSObject {
    var onToggleHud: (@MainActor () -> Void)?
    var onToggleDisplayMode: (@MainActor () -> Void)?
    var onToggleVoice: (@MainActor () -> Void)?
    var onSelectActionSpeed: (@MainActor (ActionSpeed) -> Void)?
    var onEmergencyStop: (@MainActor () -> Void)?
    var onOpenPermissions: (@MainActor () -> Void)?
    var onOpenSettings: (@MainActor () -> Void)?
    var onOpenSessions: (@MainActor () -> Void)?
    var onOpenServerLog: (@MainActor () -> Void)?
    var onQuit: (@MainActor () -> Void)?

    private let statusItem: NSStatusItem
    private let menu: NSMenu

    private let headerItem: NSMenuItem
    private let toggleHudItem: NSMenuItem
    private let toggleDisplayModeItem: NSMenuItem
    private let toggleVoiceItem: NSMenuItem
    private let speedMenuItem: NSMenuItem
    private let speedSubmenu: NSMenu
    private let speedItems: [(speed: ActionSpeed, item: NSMenuItem)]
    private let emergencyStopItem: NSMenuItem
    private let permissionsItem: NSMenuItem
    private let settingsItem: NSMenuItem
    private let recentSessionsItem: NSMenuItem
    private let openLogItem: NSMenuItem
    private let quitItem: NSMenuItem

    private var lastSnapshot: StatusBarSnapshot?

    override init() {
        self.statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        self.menu = NSMenu(title: "ADK Computer Use")
        self.menu.autoenablesItems = false

        self.headerItem = NSMenuItem(title: StatusBarState.ready.headerTitle, action: nil, keyEquivalent: "")
        self.headerItem.isEnabled = false

        self.toggleHudItem = NSMenuItem(
            title: "Show Floating Pill",
            action: #selector(handleToggleHud(_:)),
            keyEquivalent: " "
        )
        self.toggleHudItem.keyEquivalentModifierMask = [.option]

        self.toggleDisplayModeItem = NSMenuItem(
            title: "Switch to Window Mode",
            action: #selector(handleToggleDisplayMode(_:)),
            keyEquivalent: "w"
        )
        self.toggleDisplayModeItem.keyEquivalentModifierMask = [.command, .shift]

        self.toggleVoiceItem = NSMenuItem(
            title: "Start Voice",
            action: #selector(handleToggleVoice(_:)),
            keyEquivalent: "d"
        )
        self.toggleVoiceItem.keyEquivalentModifierMask = [.command]

        self.speedSubmenu = NSMenu(title: "Speed")
        self.speedSubmenu.autoenablesItems = false
        let orderedSpeeds: [ActionSpeed] = [.fast, .balanced, .deliberate]
        self.speedItems = orderedSpeeds.map { speed in
            let item = NSMenuItem(
                title: Self.actionSpeedTitle(speed),
                action: #selector(handleSelectActionSpeed(_:)),
                keyEquivalent: ""
            )
            item.representedObject = speed.rawValue
            return (speed: speed, item: item)
        }
        self.speedMenuItem = NSMenuItem(
            title: Self.speedMenuTitle(.fast),
            action: nil,
            keyEquivalent: ""
        )
        self.speedMenuItem.submenu = self.speedSubmenu

        self.emergencyStopItem = NSMenuItem(
            title: "Emergency Stop (Esc ×2)",
            action: #selector(handleEmergencyStop(_:)),
            keyEquivalent: ""
        )

        self.permissionsItem = NSMenuItem(
            title: "Permissions…  ⚠ Action needed",
            action: #selector(handleOpenPermissions(_:)),
            keyEquivalent: ""
        )

        self.settingsItem = NSMenuItem(
            title: "Settings…",
            action: #selector(handleOpenSettings(_:)),
            keyEquivalent: ","
        )
        self.settingsItem.keyEquivalentModifierMask = [.command]

        self.recentSessionsItem = NSMenuItem(
            title: "Recent Sessions…",
            action: #selector(handleOpenSessions(_:)),
            keyEquivalent: ""
        )

        self.openLogItem = NSMenuItem(
            title: "Open Server Log",
            action: #selector(handleOpenServerLog(_:)),
            keyEquivalent: ""
        )

        self.quitItem = NSMenuItem(
            title: "Quit ADK Computer Use",
            action: #selector(handleQuit(_:)),
            keyEquivalent: "q"
        )
        self.quitItem.keyEquivalentModifierMask = [.command]

        super.init()

        let actionableItems = [
            toggleHudItem,
            toggleDisplayModeItem,
            toggleVoiceItem,
            emergencyStopItem,
            permissionsItem,
            settingsItem,
            recentSessionsItem,
            openLogItem,
            quitItem,
        ]
        for item in actionableItems {
            item.target = self
            item.isEnabled = true
        }

        for entry in speedItems {
            entry.item.target = self
            entry.item.isEnabled = true
            speedSubmenu.addItem(entry.item)
        }
        speedMenuItem.isEnabled = true

        menu.addItem(headerItem)
        menu.addItem(NSMenuItem.separator())
        menu.addItem(toggleHudItem)
        menu.addItem(toggleDisplayModeItem)
        menu.addItem(toggleVoiceItem)
        menu.addItem(speedMenuItem)
        menu.addItem(emergencyStopItem)
        menu.addItem(NSMenuItem.separator())
        menu.addItem(permissionsItem)
        menu.addItem(settingsItem)
        menu.addItem(recentSessionsItem)
        menu.addItem(openLogItem)
        menu.addItem(NSMenuItem.separator())
        menu.addItem(quitItem)

        statusItem.menu = menu
        if let button = statusItem.button {
            button.imagePosition = .imageOnly
            button.toolTip = "ADK Computer Use"
            button.setAccessibilityLabel("ADK Computer Use")
        }

        update(StatusBarSnapshot(
            state: .ready,
            isHudVisible: false,
            isVoiceActive: false,
            allPermissionsGranted: false
        ))
    }

    func update(_ snapshot: StatusBarSnapshot) {
        let iconChanged = lastSnapshot?.state != snapshot.state
        lastSnapshot = snapshot

        headerItem.title = snapshot.state.headerTitle
        switch snapshot.displayMode {
        case .pill:
            toggleHudItem.title = snapshot.isHudVisible ? "Hide Floating Pill" : "Show Floating Pill"
            toggleDisplayModeItem.title = "Switch to Window Mode"
        case .window:
            toggleHudItem.title = snapshot.isHudVisible ? "Hide ComputerUse Window" : "Show ComputerUse Window"
            toggleDisplayModeItem.title = "Switch to Floating Pill"
        }
        toggleVoiceItem.title = snapshot.isVoiceActive ? "Mute Voice" : "Start Voice"
        speedMenuItem.title = Self.speedMenuTitle(snapshot.actionSpeed)
        for entry in speedItems {
            entry.item.state = (entry.speed == snapshot.actionSpeed) ? .on : .off
        }
        permissionsItem.title = snapshot.allPermissionsGranted
            ? "Permissions…  ✓ All granted"
            : "Permissions…  ⚠ Action needed"

        if let button = statusItem.button {
            button.toolTip = snapshot.state.headerTitle
            if iconChanged || button.image == nil {
                button.image = Self.makeStatusIcon(for: snapshot.state)
            }
        }
    }

    func teardown() {
        NSStatusBar.system.removeStatusItem(statusItem)
    }

    // MARK: - Actions

    @objc private func handleToggleHud(_ sender: Any?) {
        onToggleHud?()
    }

    @objc private func handleToggleDisplayMode(_ sender: Any?) {
        onToggleDisplayMode?()
    }

    @objc private func handleToggleVoice(_ sender: Any?) {
        onToggleVoice?()
    }

    @objc private func handleSelectActionSpeed(_ sender: NSMenuItem) {
        guard let raw = sender.representedObject as? String,
              let speed = ActionSpeed(rawValue: raw)
        else {
            return
        }
        onSelectActionSpeed?(speed)
    }

    static func actionSpeedTitle(_ speed: ActionSpeed) -> String {
        switch speed {
        case .fast: return "Fast"
        case .balanced: return "Balanced"
        case .deliberate: return "Slow"
        }
    }

    static func speedMenuTitle(_ speed: ActionSpeed) -> String {
        "Speed: \(actionSpeedTitle(speed))"
    }

    @objc private func handleEmergencyStop(_ sender: Any?) {
        onEmergencyStop?()
    }

    @objc private func handleOpenPermissions(_ sender: Any?) {
        onOpenPermissions?()
    }

    @objc private func handleOpenSettings(_ sender: Any?) {
        onOpenSettings?()
    }

    @objc private func handleOpenSessions(_ sender: Any?) {
        onOpenSessions?()
    }

    @objc private func handleOpenServerLog(_ sender: Any?) {
        onOpenServerLog?()
    }

    @objc private func handleQuit(_ sender: Any?) {
        onQuit?()
    }

    // MARK: - ADK Menu Bar Status Icon

    private static let cachedLogoImage: NSImage? = {
        guard let url = Bundle.main.url(forResource: "ADKLogo", withExtension: "png") else {
            return nil
        }
        return NSImage(contentsOf: url)
    }()

    /// Renders a crisp 18x18pt ADK logo (or vector ADK bot+brackets fallback)
    /// composited inside a transparency layer so the status badge knockout ring
    /// never punches through menu bar vibrancy.
    private static func makeStatusIcon(for state: StatusBarState) -> NSImage {
        let size = NSSize(width: 18, height: 18)
        let logo = cachedLogoImage
        let isTemplateState = (logo == nil && state == .ready)
        let badgeRGB: (CGFloat, CGFloat, CGFloat)?
        switch state {
        case .ready:
            badgeRGB = nil
        case .listening:
            badgeRGB = (0.055, 0.647, 0.914) // #0ea5e9 luminous sky-cyan
        case .acting:
            badgeRGB = (0.063, 0.725, 0.506) // #10b981 emerald
        case .setupRequired:
            badgeRGB = (0.961, 0.620, 0.043) // #f59e0b amber
        }

        let image = NSImage(size: size, flipped: false) { rect in
            guard let nsCtx = NSGraphicsContext.current else { return false }
            let cgCtx = nsCtx.cgContext
            cgCtx.beginTransparencyLayer(auxiliaryInfo: nil)
            defer { cgCtx.endTransparencyLayer() }

            if let logo {
                nsCtx.imageInterpolation = .high
                let drawRect = rect.insetBy(dx: 0.5, dy: 0.5)
                logo.draw(
                    in: drawRect,
                    from: .zero,
                    operation: .sourceOver,
                    fraction: 1.0
                )
            } else {
                Self.drawFallbackBotAndBrackets(in: rect, isTemplate: isTemplateState)
            }

            // Colored status badge dot at bottom-right when active or setup is needed.
            if let (r, g, b) = badgeRGB {
                let isListening = (state == .listening)
                let badgeRadius: CGFloat = isListening ? 3.0 : 2.6
                let edgeInset: CGFloat = isListening ? 4.0 : 3.2
                let badgeCenter = NSPoint(x: rect.maxX - edgeInset, y: rect.minY + edgeInset)

                // Knockout ring inside transparency layer keeps badge crisp without breaking vibrancy.
                cgCtx.saveGState()
                cgCtx.setBlendMode(.clear)
                let cutRadius = badgeRadius + 1.1
                let cutRect = CGRect(
                    x: badgeCenter.x - cutRadius,
                    y: badgeCenter.y - cutRadius,
                    width: cutRadius * 2.0,
                    height: cutRadius * 2.0
                )
                cgCtx.fillEllipse(in: cutRect)
                cgCtx.restoreGState()

                if isListening {
                    let haloRadius = badgeRadius + 0.95
                    let haloRect = NSRect(
                        x: badgeCenter.x - haloRadius,
                        y: badgeCenter.y - haloRadius,
                        width: haloRadius * 2.0,
                        height: haloRadius * 2.0
                    )
                    NSColor(srgbRed: 0.220, green: 0.741, blue: 0.973, alpha: 0.34).setFill()
                    NSBezierPath(ovalIn: haloRect).fill()
                }

                let dotRect = NSRect(
                    x: badgeCenter.x - badgeRadius,
                    y: badgeCenter.y - badgeRadius,
                    width: badgeRadius * 2.0,
                    height: badgeRadius * 2.0
                )
                NSColor(srgbRed: r, green: g, blue: b, alpha: 1.0).setFill()
                NSBezierPath(ovalIn: dotRect).fill()
            }

            return true
        }
        image.isTemplate = isTemplateState
        return image
    }

    private static func drawFallbackBotAndBrackets(in rect: NSRect, isTemplate: Bool) {
        let inkColor: NSColor = isTemplate ? .black : .labelColor
        inkColor.setStroke()
        inkColor.setFill()

        // Left '<' bracket.
        let leftBracket = NSBezierPath()
        leftBracket.move(to: NSPoint(x: rect.minX + 3.6, y: rect.midY + 3.8))
        leftBracket.line(to: NSPoint(x: rect.minX + 1.1, y: rect.midY))
        leftBracket.line(to: NSPoint(x: rect.minX + 3.6, y: rect.midY - 3.8))
        leftBracket.lineWidth = 1.4
        leftBracket.lineCapStyle = .round
        leftBracket.lineJoinStyle = .round
        leftBracket.stroke()

        // Right '>' bracket.
        let rightBracket = NSBezierPath()
        rightBracket.move(to: NSPoint(x: rect.maxX - 3.6, y: rect.midY + 3.8))
        rightBracket.line(to: NSPoint(x: rect.maxX - 1.1, y: rect.midY))
        rightBracket.line(to: NSPoint(x: rect.maxX - 3.6, y: rect.midY - 3.8))
        rightBracket.lineWidth = 1.4
        rightBracket.lineCapStyle = .round
        rightBracket.lineJoinStyle = .round
        rightBracket.stroke()

        // Central rounded bot head.
        let headRect = NSRect(x: rect.midX - 4.0, y: rect.midY - 3.5, width: 8.0, height: 6.6)
        let headPath = NSBezierPath(roundedRect: headRect, xRadius: 2.0, yRadius: 2.0)
        headPath.lineWidth = 1.35
        headPath.stroke()

        // Antenna stem + tip.
        let antenna = NSBezierPath()
        antenna.move(to: NSPoint(x: rect.midX, y: headRect.maxY))
        antenna.line(to: NSPoint(x: rect.midX, y: headRect.maxY + 2.0))
        antenna.lineWidth = 1.2
        antenna.lineCapStyle = .round
        antenna.stroke()
        NSBezierPath(ovalIn: NSRect(x: rect.midX - 0.9, y: headRect.maxY + 1.5, width: 1.8, height: 1.8)).fill()

        // Bot eyes.
        NSBezierPath(ovalIn: NSRect(x: rect.midX - 2.3, y: rect.midY - 0.8, width: 1.4, height: 1.4)).fill()
        NSBezierPath(ovalIn: NSRect(x: rect.midX + 0.9, y: rect.midY - 0.8, width: 1.4, height: 1.4)).fill()
    }
}
