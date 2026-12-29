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

import ApplicationServices
import CoreGraphics
import Foundation
import Testing
@testable import AdkComputerUseMac

@Suite("Host Client Hardening Regression Tests")
struct HostClientHardeningTests {

    // MARK: - HostClient Wire & TTL Expiration

    @Test("action_result emits both ax_press_status and ax_press plus ax_state_changed")
    @MainActor
    func actionResultEmitsAXPressStatusKey() {
        let info = AXElementInfo(
            role: "AXButton",
            subrole: nil,
            title: "Continue",
            appName: "Safari",
            appBundleId: "com.apple.Safari",
            windowTitle: "Docs",
            isSecureField: false,
            dialogText: "Save changes?",
            layer: "sheet"
        )
        let payload = HostClient.buildActionResultPayload(
            id: "act-42",
            ok: true,
            latencyMs: 7.5,
            postPhash: "0123456789abcdef",
            axInfo: info,
            axPressStatus: "uncertain",
            axStateChanged: true
        )

        #expect(payload["ax_press_status"] as? String == "uncertain")
        #expect(payload["ax_press"] as? String == "uncertain")
        #expect(payload["ax_state_changed"] as? Bool == true)
        #expect(payload["dialog_text"] as? String == "Save changes?")
        #expect(payload["layer"] as? String == "sheet")
    }

    @Test("ttl_ms <= 0 expires immediately even when deadline_ms is far in the future")
    @MainActor
    func nonPositiveTtlExpiresImmediately() {
        let client = HostClient(
            serverURL: URL(string: "http://127.0.0.1:8787")!,
            keychain: KeychainStore()
        )
        let futureDeadlineMs = Int64(Date().timeIntervalSince1970 * 1000) + 60_000

        let zeroTtlAction = ComputerUseAction.parse(
            from: [
                "id": "a-zero-ttl",
                "kind": "click",
                "x": 500,
                "y": 500,
                "ttl_ms": 0,
                "deadline_ms": futureDeadlineMs,
            ],
            isCommandEnvelope: false
        )
        #expect(zeroTtlAction != nil)
        #expect(client.isActionExpired(zeroTtlAction!) == true)

        let negativeTtlAction = ComputerUseAction.parse(
            from: [
                "id": "a-neg-ttl",
                "kind": "click",
                "x": 500,
                "y": 500,
                "ttl_ms": -250,
                "deadline_ms": futureDeadlineMs,
            ],
            isCommandEnvelope: false
        )
        #expect(negativeTtlAction != nil)
        #expect(client.isActionExpired(negativeTtlAction!) == true)

        let freshTtlAction = ComputerUseAction.parse(
            from: [
                "id": "a-fresh-ttl",
                "kind": "click",
                "x": 500,
                "y": 500,
                "ttl_ms": 5_000,
                "deadline_ms": 1, // Even an old absolute deadline shouldn't kill a fresh relative TTL.
            ],
            isCommandEnvelope: false
        )
        #expect(freshTtlAction != nil)
        #expect(client.isActionExpired(freshTtlAction!) == false)
    }

    @Test("ComputerUseAction parses hover command envelopes with normalized coordinates")
    func parsesHoverCommandAction() {
        let action = ComputerUseAction.parse(
            from: [
                "id": "act-hover-1",
                "kind": "hover",
                "args": [
                    "x": 640,
                    "y": 320,
                ],
                "ttl_ms": 5_000,
            ],
            isCommandEnvelope: true
        )
        #expect(action != nil)
        #expect(action?.id == "act-hover-1")
        #expect(action?.kind == "hover")
        #expect(action?.x == 640)
        #expect(action?.y == 320)
        #expect(action?.coordScale == 1000.0)
        #expect(action?.ttlMs == 5_000)
    }

    // MARK: - AppNameIndex Localized Resolution & Ambiguity Rejection

    @Test("AppNameIndex resolves localized InfoPlist.strings names, prioritizes bundle IDs, and rejects ambiguities")
    func appNameIndexLocalizedAndAmbiguityHandling() throws {
        let fm = FileManager.default
        let tmpRoot = fm.temporaryDirectory.appendingPathComponent(
            "adkcu-app-index-\(UUID().uuidString)",
            isDirectory: true
        )
        try fm.createDirectory(at: tmpRoot, withIntermediateDirectories: true)
        defer { try? fm.removeItem(at: tmpRoot) }

        func createFakeApp(
            dirName: String,
            bundleId: String,
            bundleName: String,
            localizations: [String: [String: String]]
        ) throws -> URL {
            let appURL = tmpRoot.appendingPathComponent("\(dirName).app", isDirectory: true)
            let contents = appURL.appendingPathComponent("Contents", isDirectory: true)
            let resources = contents.appendingPathComponent("Resources", isDirectory: true)
            try fm.createDirectory(at: resources, withIntermediateDirectories: true)

            let infoPlist: [String: Any] = [
                "CFBundleIdentifier": bundleId,
                "CFBundleName": bundleName,
                "CFBundleDisplayName": bundleName,
            ]
            let plistData = try PropertyListSerialization.data(
                fromPropertyList: infoPlist,
                format: .xml,
                options: 0
            )
            try plistData.write(to: contents.appendingPathComponent("Info.plist"))

            for (lproj, strings) in localizations {
                let lprojDir = resources.appendingPathComponent("\(lproj).lproj", isDirectory: true)
                try fm.createDirectory(at: lprojDir, withIntermediateDirectories: true)
                let stringsData = try PropertyListSerialization.data(
                    fromPropertyList: strings,
                    format: .binary,
                    options: 0
                )
                try stringsData.write(to: lprojDir.appendingPathComponent("InfoPlist.strings"))
            }
            return appURL
        }

        let calcURL = try createFakeApp(
            dirName: "Calculator",
            bundleId: "com.apple.calculator",
            bundleName: "Calculator",
            localizations: [
                "de": ["CFBundleDisplayName": "Rechner"],
                "it": ["CFBundleDisplayName": "Calcolatrice"],
                "fr": ["CFBundleDisplayName": "Calculette"],
            ]
        )
        let settingsURL = try createFakeApp(
            dirName: "System Settings",
            bundleId: "com.apple.systempreferences",
            bundleName: "System Settings",
            localizations: [
                "fr": ["CFBundleDisplayName": "Réglages Système"],
            ]
        )
        // Two distinct apps sharing the same localized alias "Shared Tool" -> must be rejected as ambiguous.
        _ = try createFakeApp(
            dirName: "AlphaTool",
            bundleId: "com.example.alpha",
            bundleName: "AlphaTool",
            localizations: [
                "fr": ["CFBundleDisplayName": "Outil Partagé"],
            ]
        )
        _ = try createFakeApp(
            dirName: "BetaTool",
            bundleId: "com.example.beta",
            bundleName: "BetaTool",
            localizations: [
                "fr": ["CFBundleDisplayName": "Outil Partagé"],
            ]
        )

        let index = AppNameIndex(searchDirectories: [tmpRoot])
        index.rebuildSynchronously()

        // Localized names + diacritic folding.
        #expect(index.resolveURL(for: "Rechner")?.standardizedFileURL == calcURL.standardizedFileURL)
        #expect(index.resolveURL(for: "Calcolatrice")?.standardizedFileURL == calcURL.standardizedFileURL)
        #expect(index.resolveURL(for: "Réglages Système")?.standardizedFileURL == settingsURL.standardizedFileURL)
        #expect(index.resolveURL(for: "reglages systeme")?.standardizedFileURL == settingsURL.standardizedFileURL)

        // Exact bundle ID resolution.
        #expect(index.resolveURL(for: "com.apple.calculator")?.standardizedFileURL == calcURL.standardizedFileURL)

        // Strict ambiguity rejection.
        switch index.resolve("Outil Partagé") {
        case .ambiguous:
            break
        default:
            Issue.record("Expected ambiguous collision rejection for shared localized name")
        }
        #expect(index.resolveURL(for: "Outil Partagé") == nil)

        // Multi-word / ASR-garbled qualifier prefix resolves unambiguously when the
        // trailing token uniquely matches one installed app (e.g. "MacBook Notes" /
        // "MacFood Notes" -> Notes.app, "Apple Calculator" -> Calculator.app).
        #expect(index.resolveURL(for: "MacBook Calculator")?.standardizedFileURL == calcURL.standardizedFileURL)
        #expect(index.resolveURL(for: "MacFood Calculator")?.standardizedFileURL == calcURL.standardizedFileURL)
        // Must still reject ambiguous trailing tokens or unknown apps.
        #expect(index.resolveURL(for: "My Alpha") == nil)
        #expect(index.resolveURL(for: "Scallywag") == nil)
        // Suggestions helper returns closest installed app names on miss.
        let near = index.closestInstalledAppNames(for: "Calculatr", limit: 3)
        #expect(near.contains("Calculator"))
    }

    // MARK: - OverlayManager SoM Badge Collision Filtering

    @Test("OverlayManager recognizes Go som-badge- prefix and enforces 36x32 collision spacing")
    @MainActor
    func somBadgePrefixAndCollisionFiltering() {
        #expect(OverlayManager.isSoMBadgeAnnotationID("som-badge-1") == true)
        #expect(OverlayManager.isSoMBadgeAnnotationID("som-badge-32") == true)
        #expect(OverlayManager.isSoMBadgeAnnotationID("regular-arrow-1") == false)

        let displayID = CGMainDisplayID()
        let raw: [[String: Any]] = [
            ["id": "som-badge-1", "kind": "badge", "x": 100.0, "y": 100.0, "text": "#1"],
            // Collides within 36x32 pt of som-badge-1 on any display <= 36000 px wide.
            ["id": "som-badge-2", "kind": "badge", "x": 101.0, "y": 101.0, "text": "#2"],
            // Well separated -> must survive.
            ["id": "som-badge-3", "kind": "badge", "x": 600.0, "y": 600.0, "text": "#3"],
            // Non-badge annotation -> untouched even if overlapping badge-1.
            ["id": "circle-1", "kind": "circle", "x": 100.0, "y": 100.0],
        ]

        let (filtered, changed) = OverlayManager.filterSoMBadgeCollisions(in: raw, displayID: displayID)
        #expect(changed == true)
        let keptIds = filtered.compactMap { $0["id"] as? String }
        #expect(keptIds == ["som-badge-1", "som-badge-3", "circle-1"])

        // Badge kind normalized to note with 20s default TTL.
        #expect(filtered[0]["kind"] as? String == "note")
        #expect(filtered[0]["ttl_s"] as? Double == 20.0)
    }

    // MARK: - InputInjector Denylist Safety Guard

    @Test("InputInjector denylists password managers and System Settings privacy panes")
    func denylistedAppsAndPrivacyPanesBlocked() {
        let onePassword = AXElementInfo(
            role: "AXWindow",
            subrole: nil,
            title: nil,
            appName: "1Password",
            appBundleId: "com.1password.1password",
            windowTitle: "Vault",
            isSecureField: false
        )
        #expect(InputInjector.denylistedReason(for: onePassword) != nil)

        let privacyPane = AXElementInfo(
            role: "AXWindow",
            subrole: nil,
            title: "Accessibility",
            appName: "System Settings",
            appBundleId: "com.apple.systempreferences",
            windowTitle: "Privacy & Security",
            isSecureField: false
        )
        #expect(InputInjector.denylistedReason(for: privacyPane) != nil)

        let generalPane = AXElementInfo(
            role: "AXWindow",
            subrole: nil,
            title: "Dark",
            appName: "System Settings",
            appBundleId: "com.apple.systempreferences",
            windowTitle: "Appearance",
            isSecureField: false
        )
        #expect(InputInjector.denylistedReason(for: generalPane) == nil)
    }

    @Test("System Settings allows non-privacy panes with empty windowTitle when pane heading or control is readable, and stays fail-closed for privacy or empty metadata")
    func systemSettingsEmptyWindowTitleBatteryVsPrivacyFailClosed() {
        // 1. Empty windowTitle + "Battery" pane heading -> ALLOWED.
        let batteryByHeading = AXElementInfo(
            role: "AXButton",
            subrole: nil,
            title: nil,
            appName: "System Settings",
            appBundleId: "com.apple.systempreferences",
            windowTitle: "",
            isSecureField: false,
            paneContext: "Battery"
        )
        #expect(InputInjector.denylistedReason(for: batteryByHeading) == nil)

        // 2. Empty windowTitle + "Battery" sidebar control description -> ALLOWED.
        let batteryByControl = AXElementInfo(
            role: "AXRow",
            subrole: nil,
            title: "Battery",
            appName: "System Settings",
            appBundleId: "com.apple.systempreferences",
            windowTitle: "",
            isSecureField: false
        )
        #expect(InputInjector.denylistedReason(for: batteryByControl) == nil)

        // 3. Empty windowTitle + "Privacy & Security" or "Accessibility" heading/control -> DENIED.
        let privacyByHeading = AXElementInfo(
            role: "AXButton",
            subrole: nil,
            title: "Allow",
            appName: "System Settings",
            appBundleId: "com.apple.systempreferences",
            windowTitle: "",
            isSecureField: false,
            paneContext: "Privacy & Security"
        )
        #expect(InputInjector.denylistedReason(for: privacyByHeading) == "com.apple.systempreferences (privacy pane)")

        let accessibilityByControl = AXElementInfo(
            role: "AXRow",
            subrole: nil,
            title: "Accessibility",
            appName: "System Settings",
            appBundleId: "com.apple.systempreferences",
            windowTitle: "",
            isSecureField: false
        )
        #expect(InputInjector.denylistedReason(for: accessibilityByControl) == "com.apple.systempreferences (privacy pane)")

        // 4. All metadata genuinely empty (or only generic "System Settings") -> fail-closed DENIED.
        let completelyEmpty = AXElementInfo(
            role: "AXGroup",
            subrole: nil,
            title: "",
            appName: "System Settings",
            appBundleId: "com.apple.systempreferences",
            windowTitle: "",
            isSecureField: false,
            paneContext: nil
        )
        #expect(InputInjector.denylistedReason(for: completelyEmpty) == "com.apple.systempreferences (privacy pane)")

        let onlyGenericTitle = AXElementInfo(
            role: "AXWindow",
            subrole: nil,
            title: nil,
            appName: "System Settings",
            appBundleId: "com.apple.systempreferences",
            windowTitle: "System Settings",
            isSecureField: false,
            paneContext: "System Settings"
        )
        #expect(InputInjector.denylistedReason(for: onlyGenericTitle) == "com.apple.systempreferences (privacy pane)")
    }

    // MARK: - InputInjector Drag / Synthetic Cursor Motion Settle Verification

    private final class AtomicIntBox: @unchecked Sendable {
        private let lock = NSLock()
        private var _value: Int = 0
        var value: Int {
            lock.lock()
            defer { lock.unlock() }
            return _value
        }
        @discardableResult
        func increment() -> Int {
            lock.lock()
            defer { lock.unlock() }
            _value += 1
            return _value
        }
    }

    @Test("verifySyntheticCursorMoved succeeds when async cursor update settles after 2 poll ticks")
    func syntheticCursorSettlesAfterAsyncLagWithoutFalseDenial() async throws {
        let start = CGPoint(x: 100, y: 200)
        let target = CGPoint(x: 420, y: 200)
        let readCalls = AtomicIntBox()
        let sleepCalls = AtomicIntBox()
        let warpCalls = AtomicIntBox()

        let moved = try await InputInjector.verifySyntheticCursorMoved(
            from: start,
            to: target,
            distance: 320,
            drag: true,
            maxPolls: 4,
            pollIntervalMs: 8,
            readLocation: {
                // Initial read (#1) and poll #1 (#2) still report `start`; poll #2 (#3) settles at `target`.
                let n = readCalls.increment()
                return n >= 3 ? target : start
            },
            isLeftButtonDown: { true },
            warpCursor: { _ in
                warpCalls.increment()
                return .success
            },
            sleepMs: { _ in
                sleepCalls.increment()
            }
        )

        #expect(moved == true)
        #expect(sleepCalls.value == 2)
        #expect(warpCalls.value == 0)
    }

    @Test("verifySyntheticCursorMoved recovers drag via CGWarpMouseCursorPosition when left button is down")
    func syntheticDragRecoversViaWarpWhenButtonDown() async throws {
        let start = CGPoint(x: 120, y: 180)
        let target = CGPoint(x: 120, y: 520)
        let warpCalls = AtomicIntBox()
        let sleepCalls = AtomicIntBox()

        let moved = try await InputInjector.verifySyntheticCursorMoved(
            from: start,
            to: target,
            distance: 340,
            drag: true,
            maxPolls: 4,
            pollIntervalMs: 8,
            readLocation: {
                warpCalls.value > 0 ? target : start
            },
            isLeftButtonDown: { true },
            warpCursor: { _ in
                warpCalls.increment()
                return .success
            },
            sleepMs: { _ in
                sleepCalls.increment()
            }
        )

        #expect(moved == true)
        #expect(warpCalls.value == 1)
        #expect(sleepCalls.value == 5)
    }

    @Test("verifySyntheticCursorMoved detects genuinely frozen cursor across all poll ticks")
    func syntheticCursorFrozenAcrossAllPollsDetectsDenial() async throws {
        let start = CGPoint(x: 100, y: 200)
        let target = CGPoint(x: 420, y: 200)
        let moveSleeps = AtomicIntBox()

        // Non-drag frozen cursor -> denial detected after maxPolls.
        let nonDragMoved = try await InputInjector.verifySyntheticCursorMoved(
            from: start,
            to: target,
            distance: 320,
            drag: false,
            maxPolls: 4,
            pollIntervalMs: 8,
            readLocation: { start },
            isLeftButtonDown: { false },
            warpCursor: { _ in .success },
            sleepMs: { _ in moveSleeps.increment() }
        )
        #expect(nonDragMoved == false)
        #expect(moveSleeps.value == 4)

        // Drag frozen cursor when button-down did NOT take effect -> denial detected cleanly.
        let dragSleeps = AtomicIntBox()
        let dragWarpCalls = AtomicIntBox()
        let dragMoved = try await InputInjector.verifySyntheticCursorMoved(
            from: start,
            to: target,
            distance: 320,
            drag: true,
            maxPolls: 4,
            pollIntervalMs: 8,
            readLocation: { start },
            isLeftButtonDown: { false },
            warpCursor: { _ in
                dragWarpCalls.increment()
                return .success
            },
            sleepMs: { _ in dragSleeps.increment() }
        )
        #expect(dragMoved == false)
        #expect(dragSleeps.value == 4)
        #expect(dragWarpCalls.value == 0)
    }

    // MARK: - wait_for_change Parsing & Bounded Polling Loop

    @Test("ComputerUseAction parses wait_for_change args with defaults, clamping, and follow-up actions")
    func parsesWaitForChangeActionSpec() {
        let defaultAction = ComputerUseAction.parse(
            from: [
                "id": "wfc-default",
                "kind": "wait_for_change",
                "args": [
                    "x": 512,
                    "y": 384,
                ],
            ],
            isCommandEnvelope: true
        )
        #expect(defaultAction != nil)
        #expect(defaultAction?.kind == "wait_for_change")
        #expect(defaultAction?.waitForChange?.timeoutMs == 1500)
        #expect(defaultAction?.waitForChange?.minWaitMs == 0)
        #expect(defaultAction?.waitForChange?.pollMs == 45)
        #expect(defaultAction?.waitForChange?.radiusPx == 64)
        #expect(defaultAction?.waitForChange?.cropSizePx == 128)
        #expect(defaultAction?.waitForChange?.thenClick == false)

        let customAction = ComputerUseAction.parse(
            from: [
                "id": "wfc-custom",
                "kind": "wait_for_change",
                "args": [
                    "x": 300,
                    "y": 400,
                    "timeout_ms": 99_999,
                    "min_wait_ms": 120,
                    "poll_ms": 50,
                    "radius": 96,
                    "then_click": true,
                    "click_x": 310,
                    "click_y": 410,
                    "then_key": "return",
                ],
            ],
            isCommandEnvelope: true
        )
        #expect(customAction?.waitForChange?.timeoutMs == 5000)
        #expect(customAction?.waitForChange?.minWaitMs == 120)
        #expect(customAction?.waitForChange?.pollMs == 50)
        #expect(customAction?.waitForChange?.radiusPx == 96)
        #expect(customAction?.waitForChange?.thenClick == true)
        #expect(customAction?.waitForChange?.clickX == 310)
        #expect(customAction?.waitForChange?.clickY == 410)
        #expect(customAction?.waitForChange?.thenKey == "return")
    }

    @Test("runWaitForChangeLoop exits early on visual dHash delta and cleanly times out when static")
    func waitForChangeDetectsDeltaAndRespectsBoundedTimeout() async throws {
        // 1. Visual change arrives on poll #2 (Hamming distance 8 >= 4) -> exits early with new hash.
        let clock = AtomicIntBox()
        let sampleCount = AtomicIntBox()
        let spec = WaitForChangeSpec(
            timeoutMs: 1500,
            minWaitMs: 0,
            pollMs: 45,
            radiusPx: 64,
            minHammingDistance: 4,
            thenClick: false,
            clickX: nil,
            clickY: nil,
            thenKey: nil,
            stepClickX: nil,
            stepClickY: nil,
            stepKey: nil,
            maxSteps: 20
        )

        let changedResult = try await AppDelegate.runWaitForChangeLoop(
            spec: spec,
            sampleFrame: { isBaseline in
                if isBaseline { return "0000000000000000" }
                let n = sampleCount.increment()
                // Poll 1: 1-bit jitter (ignored); Poll 2: 8-bit visual change (triggers!).
                return n >= 2 ? "00000000000000ff" : "0000000000000001"
            },
            sleepMs: { ms in
                for _ in 0..<ms { clock.increment() }
            },
            nowMs: { Int64(clock.value) }
        )
        #expect(changedResult.changed == true)
        #expect(changedResult.postPhash == "00000000000000ff")
        #expect(changedResult.polls == 2)
        #expect(clock.value < 1500)

        // 2. Completely static screen -> exits cleanly at bounded timeout (changed == false).
        let staticClock = AtomicIntBox()
        let staticSpec = WaitForChangeSpec(
            timeoutMs: 200,
            minWaitMs: 40,
            pollMs: 45,
            radiusPx: 64,
            minHammingDistance: 4,
            thenClick: false,
            clickX: nil,
            clickY: nil,
            thenKey: nil,
            stepClickX: nil,
            stepClickY: nil,
            stepKey: nil,
            maxSteps: 20
        )
        let staticResult = try await AppDelegate.runWaitForChangeLoop(
            spec: staticSpec,
            sampleFrame: { _ in "0000000000000000" },
            sleepMs: { ms in
                for _ in 0..<ms { staticClock.increment() }
            },
            nowMs: { Int64(staticClock.value) }
        )
        #expect(staticResult.changed == false)
        #expect(staticResult.postPhash == "0000000000000000")
        #expect(staticClock.value >= 200)
        #expect(staticResult.polls >= 1)
    }

    @Test("HudPanel floating captions and synthetic pointer actions stay 100% click-through")
    func hudPanelClickThroughPolicy() {
        // Panel at bottom-center: x=400..800, y=40..160 (height 120; top is y=160 in AppKit coords).
        // Minimized pill orb sits at bottom-center of the panel (CSS top=76..116, left=170..230).
        // Floating caption sits above it (CSS top=10..56, left=40..360) and is NOT in interactiveHitRects.
        let panelFrame = NSRect(x: 400, y: 40, width: 400, height: 120)
        let orbHitRect = CGRect(x: 170, y: 76, width: 60, height: 40)

        // 1. Cursor over floating caption area (CSS x=200, y=28 -> AppKit x=600, y=132) -> click-through!
        #expect(HudPanel.shouldIgnoreMouseEvents(
            isVisible: true,
            isTemporarilyParked: false,
            isSyntheticClickThrough: false,
            isSafetyGateActive: false,
            isComposerFocused: false,
            isDragging: false,
            panelFrame: panelFrame,
            mouseLocation: CGPoint(x: 600, y: 132),
            interactiveHitRects: [orbHitRect]
        ) == true)

        // 2. Cursor directly over minimized orb button (CSS x=200, y=96 -> AppKit x=600, y=64) -> interactive!
        #expect(HudPanel.shouldIgnoreMouseEvents(
            isVisible: true,
            isTemporarilyParked: false,
            isSyntheticClickThrough: false,
            isSafetyGateActive: false,
            isComposerFocused: false,
            isDragging: false,
            panelFrame: panelFrame,
            mouseLocation: CGPoint(x: 600, y: 64),
            interactiveHitRects: [orbHitRect]
        ) == false)

        // 3. Synthetic computer click directly over the minimized orb -> click-through!
        #expect(HudPanel.shouldIgnoreMouseEvents(
            isVisible: true,
            isTemporarilyParked: false,
            isSyntheticClickThrough: true,
            isSafetyGateActive: false,
            isComposerFocused: false,
            isDragging: false,
            panelFrame: panelFrame,
            mouseLocation: CGPoint(x: 600, y: 64),
            interactiveHitRects: [orbHitRect]
        ) == true)

        // 4. Active safety confirmation gate -> always interactive (never click-through).
        #expect(HudPanel.shouldIgnoreMouseEvents(
            isVisible: true,
            isTemporarilyParked: false,
            isSyntheticClickThrough: true,
            isSafetyGateActive: true,
            isComposerFocused: false,
            isDragging: false,
            panelFrame: panelFrame,
            mouseLocation: CGPoint(x: 600, y: 132),
            interactiveHitRects: [orbHitRect]
        ) == false)
    }

    // MARK: - Vault Denylist, AXSelectedText Outcome, Background AX, LocalServerManager

    @Test("Vault denylist includes current shipping macOS bundle IDs alongside legacy IDs")
    func vaultDenylistIncludesCurrentShippingBundleIDs() {
        let required: [String] = [
            "com.dashlane.Dashlane",
            "com.dashlane.dashlanephonefinal",
            "com.nordsec.nordpass",
            "com.nordpass.safari.app.password.manager",
            "com.keepersecurity.passwordmanager",
            "com.callpod.keepermac.lite",
            "com.lastpass.LastPass",
            "com.lastpass.lastpassmacdesktop",
            "com.apple.Passwords",
            "com.apple.Passwords.MenuBarExtra",
        ]
        for bid in required {
            #expect(InputInjector.denylistedBundleIds.contains(bid))
        }
    }

    @Test("AXSelectedText 3-state outcome avoids double-typing on timeout or stale count reads")
    func axSelectedTextInsertOutcomePreventsDoubleTypingOnAmbiguousWrite() {
        #expect(
            InputInjector.classifyAXSelectedTextSetResult(setStatus: .success, countChanged: true) == .inserted
        )
        #expect(
            InputInjector.classifyAXSelectedTextSetResult(setStatus: .success, countChanged: false) == .uncertain
        )
        #expect(
            InputInjector.classifyAXSelectedTextSetResult(setStatus: .cannotComplete, countChanged: false) == .uncertain
        )
        #expect(
            InputInjector.classifyAXSelectedTextSetResult(setStatus: .attributeUnsupported, countChanged: false) == .notSupported
        )
        #expect(
            InputInjector.classifyAXSelectedTextSetResult(setStatus: .actionUnsupported, countChanged: false) == .notSupported
        )
        #expect(
            InputInjector.classifyAXSelectedTextSetResult(setStatus: .noValue, countChanged: false) == .notSupported
        )
    }

    @Test("BackgroundAXExecutor.parseTopmostWindowAt targets modal/floating panels and fails closed on mismatch or denylist")
    func backgroundAXResolveWindowAllowsPanelsAndNeverClicksThrough() {
        let panelBounds: [String: Any] = ["X": 100.0, "Y": 100.0, "Width": 300.0, "Height": 200.0]
        let baseBounds: [String: Any] = ["X": 0.0, "Y": 0.0, "Width": 1200.0, "Height": 800.0]

        // Modal panel (layer 8, pid 200, win 88) above layer-0 window (pid 100, win 11).
        let modalOverBase: [[String: Any]] = [
            [
                kCGWindowLayer as String: NSNumber(value: 8),
                kCGWindowOwnerPID as String: NSNumber(value: 200),
                kCGWindowNumber as String: NSNumber(value: 88),
                kCGWindowBounds as String: panelBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            [
                kCGWindowLayer as String: NSNumber(value: 0),
                kCGWindowOwnerPID as String: NSNumber(value: 100),
                kCGWindowNumber as String: NSNumber(value: 11),
                kCGWindowBounds as String: baseBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
        ]
        let modalHit = BackgroundAXExecutor.parseTopmostWindowAt(
            point: CGPoint(x: 150, y: 150),
            in: modalOverBase,
            excludingPid: 999,
            expectedPid: 200,
            displayBoundsList: [CGRect(x: 0, y: 0, width: 1440, height: 900)],
            bundleIdForPid: { _ in nil },
            isAllowedPid: { _ in true }
        )
        #expect(modalHit?.pid == 200)
        #expect(modalHit?.windowID == 88)

        // Preflight PID mismatch (expected 100, topmost is 200) must fail closed (never click through).
        let mismatchHit = BackgroundAXExecutor.parseTopmostWindowAt(
            point: CGPoint(x: 150, y: 150),
            in: modalOverBase,
            excludingPid: 999,
            expectedPid: 100,
            displayBoundsList: [CGRect(x: 0, y: 0, width: 1440, height: 900)],
            bundleIdForPid: { _ in nil },
            isAllowedPid: { _ in true }
        )
        #expect(mismatchHit == nil)

        // Denylisted topmost window (pid 200 disallowed) must fail closed (never click through to pid 100).
        let denylistedHit = BackgroundAXExecutor.parseTopmostWindowAt(
            point: CGPoint(x: 150, y: 150),
            in: modalOverBase,
            excludingPid: 999,
            expectedPid: nil,
            displayBoundsList: [CGRect(x: 0, y: 0, width: 1440, height: 900)],
            bundleIdForPid: { _ in nil },
            isAllowedPid: { $0 != 200 }
        )
        #expect(denylistedHit == nil)

        // Status-bar popover (layer 25) above layer-0 window must return nil (never click through).
        let popoverOverBase: [[String: Any]] = [
            [
                kCGWindowLayer as String: NSNumber(value: 25),
                kCGWindowOwnerPID as String: NSNumber(value: 300),
                kCGWindowNumber as String: NSNumber(value: 3001),
                kCGWindowBounds as String: panelBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            [
                kCGWindowLayer as String: NSNumber(value: 0),
                kCGWindowOwnerPID as String: NSNumber(value: 100),
                kCGWindowNumber as String: NSNumber(value: 11),
                kCGWindowBounds as String: baseBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
        ]
        let popoverHit = BackgroundAXExecutor.parseTopmostWindowAt(
            point: CGPoint(x: 150, y: 150),
            in: popoverOverBase,
            excludingPid: 999,
            expectedPid: nil,
            displayBoundsList: [CGRect(x: 0, y: 0, width: 1440, height: 900)],
            bundleIdForPid: { _ in nil },
            isAllowedPid: { _ in true }
        )
        #expect(popoverHit == nil)

        // Non-denylisted display-spanning overlay at layer >= 20 and localized system chrome
        // (by bundle ID) are skipped so the real app window underneath still resolves.
        let fullDisplayBounds: [String: Any] = ["X": 0.0, "Y": 0.0, "Width": 1440.0, "Height": 900.0]
        let overlayAndChromeOverBase: [[String: Any]] = [
            [
                kCGWindowLayer as String: NSNumber(value: 25),
                kCGWindowOwnerPID as String: NSNumber(value: 400),
                kCGWindowOwnerName as String: "Kontrollzentrum",
                kCGWindowNumber as String: NSNumber(value: 4001),
                kCGWindowBounds as String: panelBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            [
                kCGWindowLayer as String: NSNumber(value: 25),
                kCGWindowOwnerPID as String: NSNumber(value: 401),
                kCGWindowOwnerName as String: "OverlayHelper",
                kCGWindowNumber as String: NSNumber(value: 4002),
                kCGWindowBounds as String: fullDisplayBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
            [
                kCGWindowLayer as String: NSNumber(value: 0),
                kCGWindowOwnerPID as String: NSNumber(value: 100),
                kCGWindowNumber as String: NSNumber(value: 11),
                kCGWindowBounds as String: baseBounds,
                kCGWindowAlpha as String: NSNumber(value: 1.0),
            ],
        ]
        let underOverlayHit = BackgroundAXExecutor.parseTopmostWindowAt(
            point: CGPoint(x: 150, y: 150),
            in: overlayAndChromeOverBase,
            excludingPid: 999,
            expectedPid: 100,
            displayBoundsList: [CGRect(x: 0, y: 0, width: 1440, height: 900)],
            bundleIdForPid: { pid in
                switch pid {
                case 400: return "com.apple.controlcenter"
                case 401: return "com.example.backdrop"
                default: return "com.apple.Safari"
                }
            },
            isAllowedPid: { _ in true }
        )
        #expect(underOverlayHit?.pid == 100)
        #expect(underOverlayHit?.windowID == 11)
    }

    @Test("BackgroundAXExecutor.classifyAXWriteResult avoids double-typing on timeout or unreadable read-back")
    func backgroundAXClassifyWriteResultThreeStateOutcome() {
        #expect(
            BackgroundAXExecutor.classifyAXWriteResult(
                setStatus: .success,
                verifiedChanged: true,
                confirmedUnchanged: false
            ) == .inserted
        )
        // Chromium/Electron silently ignored write (read-back confirmed unchanged) -> safe to fall back.
        #expect(
            BackgroundAXExecutor.classifyAXWriteResult(
                setStatus: .success,
                verifiedChanged: false,
                confirmedUnchanged: true
            ) == .notSupported
        )
        // Read-back unreadable/inconclusive after .success -> uncertain (never double-type).
        #expect(
            BackgroundAXExecutor.classifyAXWriteResult(
                setStatus: .success,
                verifiedChanged: false,
                confirmedUnchanged: false
            ) == .uncertain
        )
        #expect(
            BackgroundAXExecutor.classifyAXWriteResult(
                setStatus: .cannotComplete,
                verifiedChanged: false,
                confirmedUnchanged: false
            ) == .uncertain
        )
        #expect(
            BackgroundAXExecutor.classifyAXWriteResult(
                setStatus: .attributeUnsupported,
                verifiedChanged: false,
                confirmedUnchanged: false
            ) == .notSupported
        )
    }

    @Test("BackgroundAXExecutor keyboard routing prefers background-clicked PID over frontmost app")
    func backgroundAXKeyboardRoutingPrefersBackgroundTargetOverFrontmost() {
        let routed = BackgroundAXExecutor.resolveKeyboardTargetPid(
            backgroundPid: 456,
            frontmostPid: 123,
            isAllowed: { $0 > 0 }
        )
        #expect(routed?.pid == 456)
        #expect(routed?.isBackgroundTarget == true)

        // When background target exited or became disallowed, falls back cleanly to frontmost.
        let fallback = BackgroundAXExecutor.resolveKeyboardTargetPid(
            backgroundPid: 456,
            frontmostPid: 123,
            isAllowed: { $0 == 123 }
        )
        #expect(fallback?.pid == 123)
        #expect(fallback?.isBackgroundTarget == false)
    }

    @Test("LocalServerManager prefers bundled signed binary and refuses unverified external binaries")
    func localServerManagerPrefersBundledBinaryAndRejectsUnverifiedExternal() throws {
        let bundleURL = URL(fileURLWithPath: "/Applications/adk-computer-use.app", isDirectory: true)
        let bundledBin = bundleURL.appendingPathComponent("Contents/MacOS/adk-computer-use-server")
        let homeURL = URL(fileURLWithPath: "/Users/tester", isDirectory: true)
        let localShareBin = homeURL.appendingPathComponent(".local/share/adk-computer-use/adk-computer-use-server")
        let overrideDir = "/tmp/custom-server-dir"
        let overrideBin = URL(fileURLWithPath: overrideDir, isDirectory: true)
            .appendingPathComponent("adk-computer-use-server")

        // 1. Both bundled and ~/.local/share exist -> bundled ALWAYS wins by default.
        let pickedBundled = try LocalServerManager.locateServerBinary(
            environment: ["ADK_COMPUTER_USE_SERVER_DIR": overrideDir],
            bundleURL: bundleURL,
            executableURL: bundleURL.appendingPathComponent("Contents/MacOS/AdkComputerUseMac"),
            homeDirectoryURL: homeURL,
            isExecutable: { $0 == bundledBin || $0 == localShareBin || $0 == overrideBin },
            verifyExternalSignature: { _ in true }
        )
        #expect(pickedBundled == bundledBin)

        // 2. Only unverified ~/.local/share exists (no bundled binary) -> must refuse & throw signatureMismatch.
        #expect(throws: LocalServerError.signatureMismatch(localShareBin.path)) {
            _ = try LocalServerManager.locateServerBinary(
                environment: [:],
                bundleURL: bundleURL,
                executableURL: bundleURL.appendingPathComponent("Contents/MacOS/AdkComputerUseMac"),
                homeDirectoryURL: homeURL,
                isExecutable: { $0 == localShareBin },
                verifyExternalSignature: { _ in false }
            )
        }
        let mismatchDesc = LocalServerError.signatureMismatch(localShareBin.path).errorDescription ?? ""
        #expect(mismatchDesc.contains(localShareBin.path))
        #expect(mismatchDesc.contains("./macos/build-app.sh"))

        // 3. Verified external binary matching host signing cert succeeds when bundled binary is absent.
        let pickedVerified = try LocalServerManager.locateServerBinary(
            environment: [:],
            bundleURL: bundleURL,
            executableURL: bundleURL.appendingPathComponent("Contents/MacOS/AdkComputerUseMac"),
            homeDirectoryURL: homeURL,
            isExecutable: { $0 == localShareBin },
            verifyExternalSignature: { $0 == localShareBin }
        )
        #expect(pickedVerified == localShareBin)

        // 4. Explicit ADK_COMPUTER_USE_DEV=1 + ADK_COMPUTER_USE_SERVER_DIR overrides bundled binary.
        let pickedDev = try LocalServerManager.locateServerBinary(
            environment: [
                "ADK_COMPUTER_USE_DEV": "1",
                "ADK_COMPUTER_USE_SERVER_DIR": overrideDir,
            ],
            bundleURL: bundleURL,
            executableURL: bundleURL.appendingPathComponent("Contents/MacOS/AdkComputerUseMac"),
            homeDirectoryURL: homeURL,
            isExecutable: { $0 == bundledBin || $0 == overrideBin },
            verifyExternalSignature: { _ in false }
        )
        #expect(pickedDev == overrideBin)

        // 5. External signing policy: signed host requires matching cert; ad-hoc/unsigned host allows
        //    owner-checked fallback; damaged/invalid host signature fails closed.
        let certA = Data([0x01, 0x02, 0x03])
        let certB = Data([0x04, 0x05, 0x06])
        #expect(
            LocalServerManager.matchesExternalSigningPolicy(
                hostState: .signedWithCertificate(certA),
                candidateLeafCert: certA
            ) == true
        )
        #expect(
            LocalServerManager.matchesExternalSigningPolicy(
                hostState: .signedWithCertificate(certA),
                candidateLeafCert: certB
            ) == false
        )
        #expect(
            LocalServerManager.matchesExternalSigningPolicy(
                hostState: .signedWithCertificate(certA),
                candidateLeafCert: nil
            ) == false
        )
        #expect(
            LocalServerManager.matchesExternalSigningPolicy(
                hostState: .adhocOrUnsigned,
                candidateLeafCert: nil
            ) == true
        )
        #expect(
            LocalServerManager.matchesExternalSigningPolicy(
                hostState: .invalidSignature,
                candidateLeafCert: certA
            ) == false
        )
        #expect(
            LocalServerManager.matchesExternalSigningPolicy(
                hostState: .invalidSignature,
                candidateLeafCert: nil
            ) == false
        )
    }

    @Test("LocalServerManager.augmentedChildPATH includes existing version-manager dirs and newest nvm semver")
    func augmentedChildPATHIncludesExistingNodeVersionManagersAndNewestNvm() throws {
        let fm = FileManager.default
        let tmpHome = fm.temporaryDirectory.appendingPathComponent(
            "adkcu-path-test-\(UUID().uuidString)",
            isDirectory: true
        )
        try fm.createDirectory(at: tmpHome, withIntermediateDirectories: true)
        defer { try? fm.removeItem(at: tmpHome) }

        let voltaBin = tmpHome.appendingPathComponent(".volta/bin", isDirectory: true)
        let miseShims = tmpHome.appendingPathComponent(".local/share/mise/shims", isDirectory: true)
        let nvmOld = tmpHome.appendingPathComponent(".nvm/versions/node/v9.11.2/bin", isDirectory: true)
        let nvmMid = tmpHome.appendingPathComponent(".nvm/versions/node/v22.9.0/bin", isDirectory: true)
        let nvmPre = tmpHome.appendingPathComponent(".nvm/versions/node/v22.14.0-rc.1/bin", isDirectory: true)
        let nvmNewest = tmpHome.appendingPathComponent(".nvm/versions/node/v22.14.0/bin", isDirectory: true)
        let nvmNonSemver = tmpHome.appendingPathComponent(".nvm/versions/node/not-a-version/bin", isDirectory: true)
        let outsideTarget = tmpHome.appendingPathComponent("outside-node/bin", isDirectory: true)
        for dir in [voltaBin, miseShims, nvmOld, nvmMid, nvmPre, nvmNewest, nvmNonSemver, outsideTarget] {
            try fm.createDirectory(at: dir, withIntermediateDirectories: true)
        }
        let nvmSymlink = tmpHome.appendingPathComponent(".nvm/versions/node/v99.0.0")
        try fm.createSymbolicLink(
            at: nvmSymlink,
            withDestinationURL: tmpHome.appendingPathComponent("outside-node", isDirectory: true)
        )

        let path = LocalServerManager.augmentedChildPATH(
            existing: "/usr/bin:/bin",
            home: tmpHome.path
        )
        let parts = path.split(separator: ":").map(String.init)
        #expect(parts.contains(voltaBin.path))
        #expect(parts.contains(miseShims.path))
        #expect(!parts.contains(tmpHome.appendingPathComponent(".fnm/current/bin").path))
        #expect(!parts.contains(tmpHome.appendingPathComponent(".asdf/shims").path))
        #expect(parts.contains(nvmNewest.path))
        #expect(!parts.contains(nvmPre.path))
        #expect(!parts.contains(nvmMid.path))
        #expect(!parts.contains(nvmOld.path))
        #expect(!parts.contains(nvmNonSemver.path))
        #expect(!parts.contains(nvmSymlink.appendingPathComponent("bin").path))
    }

    @Test("PermissionsManager.buildRelaunchOpenArguments preserves Vertex env vars and remote --server args without leaking API keys")
    func relaunchOpenArgumentsPreservesNonSecretEnvAndRemoteServer() {
        let options = LaunchOptions.parse(arguments: [
            "AdkComputerUseMac",
            "--server", "https://remote.example.com:4848",
            "--pair",
            "--permissions",
        ])
        #expect(options.relaunchArguments == ["--server", "https://remote.example.com:4848"])

        let openArgs = PermissionsManager.buildRelaunchOpenArguments(
            appPath: "/Users/tester/Applications/adk-computer-use.app",
            environment: [
                "GOOGLE_GENAI_USE_VERTEXAI": "true",
                "GOOGLE_CLOUD_PROJECT": "demo-project",
                "ADK_COMPUTER_USE_LOCATION": "us-central1",
                "GEMINI_API_KEY": "AIzaShouldNeverBeInOpenArgv",
            ],
            relaunchArgs: options.relaunchArguments
        )
        #expect(openArgs == [
            "-n",
            "--env", "GOOGLE_GENAI_USE_VERTEXAI=true",
            "--env", "GOOGLE_CLOUD_PROJECT=demo-project",
            "--env", "ADK_COMPUTER_USE_LOCATION=us-central1",
            "/Users/tester/Applications/adk-computer-use.app",
            "--args",
            "--server", "https://remote.example.com:4848",
        ])
        #expect(!openArgs.contains(where: { $0.contains("AIzaShouldNeverBeInOpenArgv") }))
    }
}
