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

import Carbon
import CoreGraphics
import Foundation

/// Layout-aware character -> virtual keycode + modifier mapper backed by Carbon's
/// `UCKeyTranslate` and `TISCopyCurrentKeyboardLayoutInputSource` (with an ASCII-capable
/// fallback for non-Latin input sources).
///
/// Rebuilt exclusively on the main thread at startup and whenever
/// `kTISNotifySelectedKeyboardInputSourceChanged` fires, and queried lock-safely
/// from background `InputInjector` threads so shortcuts like `cmd+a`/`cmd+z` on
/// AZERTY, `cmd+z` on QWERTZ, and `cmd+=` on ISO keyboards always target the right
/// physical virtual keycode.
final class KeyboardLayout: @unchecked Sendable {
    static let shared = KeyboardLayout()

    struct KeyMapping: Sendable, Equatable {
        let keyCode: CGKeyCode
        let needsShift: Bool
        let needsOption: Bool
    }

    /// Primary main-keyboard virtual keycodes scanned before keypad/extended keys
    /// so digits and symbols (`0`..`9`, `+`, `-`, `=`, `/`) always resolve to the
    /// primary keyboard cluster rather than the numeric keypad.
    private static let primaryKeyCodes: [UInt16] = Array(0...50)

    /// Modifier combinations scanned in preference order (unmodified wins over Shift,
    /// Shift wins over Option, Option wins over Shift+Option).
    private static let modifierProfiles: [(modState: UInt32, shift: Bool, option: Bool)] = [
        (0, false, false),
        (UInt32((shiftKey >> 8) & 0xFF), true, false),
        (UInt32((optionKey >> 8) & 0xFF), false, true),
        (UInt32(((shiftKey | optionKey) >> 8) & 0xFF), true, true),
    ]

    private let lock = NSLock()
    private var table: [Character: KeyMapping] = [:]
    private var hasBuilt: Bool = false
    private var observer: NSObjectProtocol?

    private init() {}

    /// Builds the layout table immediately on the main thread and subscribes to
    /// `kTISNotifySelectedKeyboardInputSourceChanged` so layout switches update live.
    @MainActor
    func startObserving() {
        rebuildOnMainThread()
        guard observer == nil else { return }
        let name = Notification.Name(kTISNotifySelectedKeyboardInputSourceChanged as String)
        observer = DistributedNotificationCenter.default().addObserver(
            forName: name,
            object: nil,
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.rebuildOnMainThread()
            }
        }
    }

    @MainActor
    func stopObserving() {
        if let obs = observer {
            DistributedNotificationCenter.default().removeObserver(obs)
            observer = nil
        }
    }

    /// Rebuilds the character -> `KeyMapping` table from the current keyboard layout
    /// (plus ASCII-capable fallback for non-Latin layouts). Must run on the main thread.
    @MainActor
    func rebuildOnMainThread() {
        let kbdType = UInt32(LMGetKbdType())
        var built: [Character: KeyMapping] = [:]
        built.reserveCapacity(128)

        if let currentSource = TISCopyCurrentKeyboardLayoutInputSource()?.takeRetainedValue(),
           let data = layoutData(for: currentSource)
        {
            populate(from: data, keyboardType: kbdType, into: &built)
        }

        // Fill any missing ASCII characters (e.g. when a CJK / Cyrillic / Arabic /
        // Greek input source is active) from the system's ASCII-capable layout so
        // shortcuts like cmd+c / cmd+v / cmd+z / cmd+= remain reliable.
        if let asciiSource = TISCopyCurrentASCIICapableKeyboardLayoutInputSource()?.takeRetainedValue(),
           let asciiData = layoutData(for: asciiSource)
        {
            populate(from: asciiData, keyboardType: kbdType, into: &built)
        }

        lock.lock()
        table = built
        hasBuilt = true
        lock.unlock()
    }

    /// Thread-safe lookup for a single-character key (case-insensitive for ASCII letters).
    func keyMapping(for character: Character) -> KeyMapping? {
        let lower: Character = {
            let s = String(character).lowercased()
            return s.first ?? character
        }()
        lock.lock()
        let built = hasBuilt
        let direct = table[character] ?? table[lower]
        lock.unlock()

        if built {
            return direct
        }
        // Lazy one-shot build if queried on the main thread before `startObserving()`.
        if Thread.isMainThread {
            MainActor.assumeIsolated {
                self.rebuildOnMainThread()
            }
            lock.lock()
            let retry = table[character] ?? table[lower]
            lock.unlock()
            return retry
        }
        return nil
    }

    // MARK: - UCKeyTranslate Helpers (Main Thread)

    @MainActor
    private func layoutData(for source: TISInputSource) -> Data? {
        guard let rawPtr = TISGetInputSourceProperty(source, kTISPropertyUnicodeKeyLayoutData) else {
            return nil
        }
        let cfData = Unmanaged<CFData>.fromOpaque(rawPtr).takeUnretainedValue()
        let length = CFDataGetLength(cfData)
        guard length > 0, let bytes = CFDataGetBytePtr(cfData) else { return nil }
        return Data(bytes: bytes, count: length)
    }

    @MainActor
    private func populate(
        from uchrData: Data,
        keyboardType: UInt32,
        into map: inout [Character: KeyMapping]
    ) {
        uchrData.withUnsafeBytes { rawBuffer in
            guard let base = rawBuffer.baseAddress else { return }
            let layoutPtr = base.assumingMemoryBound(to: UCKeyboardLayout.self)

            for profile in Self.modifierProfiles {
                for vk in Self.primaryKeyCodes {
                    guard let ch = translateKey(
                        layoutPtr: layoutPtr,
                        keyCode: vk,
                        modifierKeyState: profile.modState,
                        keyboardType: keyboardType
                    ) else {
                        continue
                    }
                    let mapping = KeyMapping(
                        keyCode: CGKeyCode(vk),
                        needsShift: profile.shift,
                        needsOption: profile.option
                    )
                    if map[ch] == nil {
                        map[ch] = mapping
                    }
                    let lowerStr = String(ch).lowercased()
                    if lowerStr.count == 1, let lowerCh = lowerStr.first, map[lowerCh] == nil {
                        map[lowerCh] = mapping
                    }
                }
            }
        }
    }

    @MainActor
    private func translateKey(
        layoutPtr: UnsafePointer<UCKeyboardLayout>,
        keyCode: UInt16,
        modifierKeyState: UInt32,
        keyboardType: UInt32
    ) -> Character? {
        var deadKeyState: UInt32 = 0
        var chars = [UniChar](repeating: 0, count: 4)
        var actualLength: Int = 0
        let status = UCKeyTranslate(
            layoutPtr,
            keyCode,
            UInt16(kUCKeyActionDown),
            modifierKeyState,
            keyboardType,
            OptionBits(kUCKeyTranslateNoDeadKeysMask),
            &deadKeyState,
            chars.count,
            &actualLength,
            &chars
        )
        guard status == noErr, actualLength == 1 else {
            return nil
        }
        let str = String(utf16CodeUnits: chars, count: actualLength)
        guard str.count == 1, let ch = str.first else { return nil }
        // Ignore control / whitespace characters produced by non-printable keys.
        for scalar in ch.unicodeScalars {
            if CharacterSet.controlCharacters.contains(scalar) || scalar == " " {
                return nil
            }
        }
        return ch
    }
}
