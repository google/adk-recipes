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

import Foundation
import Testing
@testable import AdkComputerUseMac

@Suite("Wake-Word Listening Mode & Pre-Open Prefix Parsing")
struct WakeWordListeningModeTests {

    @Test("VoiceListeningMode server mapping round-trips cleanly")
    func voiceListeningModeMapping() {
        #expect(VoiceListeningMode.smart.rawValue == "smart")
        #expect(VoiceListeningMode.wakeWord.rawValue == "wake_word")
        #expect(VoiceListeningMode.pushToTalk.rawValue == "push_to_talk")

        #expect(VoiceListeningMode.smart.serverVoiceActivation == "smart")
        #expect(VoiceListeningMode.smart.serverPushToTalk == false)

        #expect(VoiceListeningMode.wakeWord.serverVoiceActivation == "wake_word")
        #expect(VoiceListeningMode.wakeWord.serverPushToTalk == false)

        #expect(VoiceListeningMode.pushToTalk.serverVoiceActivation == "smart")
        #expect(VoiceListeningMode.pushToTalk.serverPushToTalk == true)

        #expect(VoiceListeningMode.fromServer(voiceActivation: "smart", pushToTalk: false) == .smart)
        #expect(VoiceListeningMode.fromServer(voiceActivation: "wake_word", pushToTalk: false) == .wakeWord)
        #expect(VoiceListeningMode.fromServer(voiceActivation: "WAKE_WORD", pushToTalk: false) == .wakeWord)
        #expect(VoiceListeningMode.fromServer(voiceActivation: "smart", pushToTalk: true) == .pushToTalk)
        #expect(VoiceListeningMode.fromServer(voiceActivation: "wake_word", pushToTalk: true) == .pushToTalk)
    }

    @Test("HostClient.parseListeningModeSettings applies defaults and ignores unrelated settings")
    @MainActor
    func hostClientParsesListeningModeSettings() {
        let unrelated = HostClient.parseListeningModeSettings(from: [
            "voice_output": false,
            "action_speed": "fast",
        ])
        #expect(unrelated == nil)

        let wakeParsed = HostClient.parseListeningModeSettings(from: [
            "voice_activation": "wake_word",
            "wake_word": "Hey ADK",
            "push_to_talk": false,
        ])
        #expect(wakeParsed == ListeningModeSettings(
            voiceActivation: "wake_word",
            wakeWord: "Hey ADK",
            pushToTalk: false
        ))

        let fallbackParsed = HostClient.parseListeningModeSettings(from: [
            "push_to_talk": true,
        ])
        #expect(fallbackParsed == ListeningModeSettings(
            voiceActivation: "smart",
            wakeWord: "Hey ADK",
            pushToTalk: true
        ))
    }

    @Test("LocalSpeechFastpath strips Hey ADK, ADK, and custom wake phrases for pre-open hints")
    func preopenCandidateStripsWakeWordPrefixes() throws {
        let fm = FileManager.default
        let tmpRoot = fm.temporaryDirectory.appendingPathComponent("adk-wakeword-test-\(UUID().uuidString)", isDirectory: true)
        try fm.createDirectory(at: tmpRoot, withIntermediateDirectories: true)
        defer { try? fm.removeItem(at: tmpRoot) }

        let appURL = tmpRoot.appendingPathComponent("Google Chrome.app", isDirectory: true)
        let contentsURL = appURL.appendingPathComponent("Contents", isDirectory: true)
        try fm.createDirectory(at: contentsURL, withIntermediateDirectories: true)
        let plist: [String: Any] = [
            "CFBundleIdentifier": "com.google.Chrome",
            "CFBundleName": "Google Chrome",
            "CFBundleDisplayName": "Chrome",
        ]
        let plistData = try PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0)
        try plistData.write(to: contentsURL.appendingPathComponent("Info.plist"))

        let index = AppNameIndex(searchDirectories: [tmpRoot])
        index.rebuildSynchronously()

        let fromCommaWake = LocalSpeechFastpath.extractPreopenCandidate(
            from: "Hey ADK, open Chrome and search weather",
            appIndex: index
        )
        #expect(fromCommaWake?.bundleId == "com.google.Chrome")

        let fromSpaceWake = LocalSpeechFastpath.extractPreopenCandidate(
            from: "Hey ADK open Chrome and open maps",
            appIndex: index
        )
        #expect(fromSpaceWake?.bundleId == "com.google.Chrome")

        let fromShortWake = LocalSpeechFastpath.extractPreopenCandidate(
            from: "ADK, please open Chrome and check calendar",
            appIndex: index
        )
        #expect(fromShortWake?.bundleId == "com.google.Chrome")

        let fromCustomWake = LocalSpeechFastpath.extractPreopenCandidate(
            from: "Hey Studio, open Chrome and check mail",
            appIndex: index,
            wakeWord: "Hey Studio"
        )
        #expect(fromCustomWake?.bundleId == "com.google.Chrome")

        let nonBoundary = LocalSpeechFastpath.extractPreopenCandidate(
            from: "adktool open Chrome and search",
            appIndex: index
        )
        #expect(nonBoundary == nil)

        let fastpath = LocalSpeechFastpath()
        #expect(fastpath.currentWakeWord == "Hey ADK")
        fastpath.setWakeWord("  Hey Studio  ")
        #expect(fastpath.currentWakeWord == "Hey Studio")
        fastpath.setWakeWord("   ")
        #expect(fastpath.currentWakeWord == "Hey ADK")
    }
}
