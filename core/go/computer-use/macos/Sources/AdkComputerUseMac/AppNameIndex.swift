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

/// Indexed macOS application bundle entry supporting both canonical and localized names
/// (`*.lproj/InfoPlist.strings` `CFBundleDisplayName` and `CFBundleName`).
struct IndexedApp: Sendable, Equatable {
    let url: URL
    let bundleId: String
    let canonicalName: String
    let localizedNames: Set<String>
}

/// Asynchronous localized macOS application name index across `/Applications`,
/// `/System/Applications`, `/System/Applications/Utilities`, and `~/Applications`.
///
/// Resolution strictly prioritizes:
/// 1. Exact bundle identifier match (`com.apple.calculator`)
/// 2. Exact canonical bundle identity match (bundle filename stem / `Info.plist` `CFBundleName` / `CFBundleDisplayName`)
/// 3. Exact localized name match (`InfoPlist.strings`, e.g. `"Réglages Système"`, `"Rechner"`, `"Calcolatrice"`)
/// 4. Diacritic-folded localized name match (`"reglages systeme"`)
///
/// Ambiguous collisions (two or more distinct bundles sharing the same name key) are
/// strictly rejected (returning `nil`) so an app command never launches the wrong app.
final class AppNameIndex: @unchecked Sendable {
    static let shared = AppNameIndex()

    /// Conservative read-only allowlist of installed desktop apps eligible for speculative
    /// `preopen_hint` emission during partial speech (`"open <app> and ..."`).
    /// Excludes terminals, shells, password managers, System Settings, and unknown binaries.
    static let preopenAllowlistedBundleIds: Set<String> = [
        "com.apple.Safari",
        "com.google.Chrome",
        "org.mozilla.firefox",
        "company.thebrowser.Browser",
        "com.brave.Browser",
        "com.microsoft.edgemac",
        "com.apple.Notes",
        "com.apple.mail",
        "com.apple.iCal",
        "com.apple.reminders",
        "com.apple.MobileSMS",
        "com.apple.finder",
        "com.apple.Preview",
        "com.apple.calculator",
        "com.apple.TextEdit",
        "com.apple.Music",
        "com.spotify.client",
        "com.tinyspeck.slackmacgap",
        "com.hnc.Discord",
        "us.zoom.xos",
        "com.microsoft.VSCode",
        "com.todesktop.230313mzl4w4u92", // Cursor
        "com.apple.dt.Xcode",
        "com.apple.iWork.Pages",
        "com.apple.iWork.Numbers",
        "com.apple.iWork.Keynote",
        "com.apple.Photos",
        "com.apple.Maps",
        "com.apple.weather",
        "com.apple.clock",
        "com.apple.AddressBook",
        "com.apple.stocks",
        "com.apple.VoiceMemos",
        "com.apple.freeform",
        "com.apple.iBooksX",
        "com.apple.podcasts",
        "com.apple.TV",
        "com.apple.FaceTime",
        "notion.id",
        "md.obsidian",
        "com.figma.Desktop",
        "com.linear",
    ]

    private struct Snapshot {
        var byBundleId: [String: IndexedApp] = [:]
        var byCanonicalExact: [String: [IndexedApp]] = [:]
        var byCanonicalFolded: [String: [IndexedApp]] = [:]
        var byLocalizedExact: [String: [IndexedApp]] = [:]
        var byLocalizedFolded: [String: [IndexedApp]] = [:]
    }

    private let searchDirectories: [URL]
    private let lock = NSLock()
    private var snapshot = Snapshot()
    private var hasStartedIndexing = false
    private var hasCompletedIndexing = false

    init(searchDirectories: [URL]? = nil) {
        self.searchDirectories = searchDirectories ?? [
            URL(fileURLWithPath: "/Applications", isDirectory: true),
            URL(fileURLWithPath: "/System/Applications", isDirectory: true),
            URL(fileURLWithPath: "/System/Applications/Utilities", isDirectory: true),
            FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent("Applications", isDirectory: true),
        ]
    }

    /// Triggers one-shot asynchronous startup indexing on a background `.utility` queue.
    func startAsyncIndexing() {
        lock.lock()
        if hasStartedIndexing {
            lock.unlock()
            return
        }
        hasStartedIndexing = true
        lock.unlock()

        let dirs = searchDirectories
        DispatchQueue.global(qos: .utility).async { [weak self] in
            let built = Self.buildSnapshot(from: dirs)
            self?.applySnapshot(built)
        }
    }

    /// Synchronously rebuilds the index (useful for deterministic unit tests or cold fallback).
    func rebuildSynchronously() {
        let built = Self.buildSnapshot(from: searchDirectories)
        applySnapshot(built)
    }

    private func applySnapshot(_ built: Snapshot) {
        lock.lock()
        snapshot = built
        hasStartedIndexing = true
        hasCompletedIndexing = true
        lock.unlock()
    }

    enum Resolution: Sendable, Equatable {
        case matched(IndexedApp)
        case ambiguous
        case notFound
    }

    /// Resolves a user-spoken or localized app name / bundle identifier with explicit
    /// `.ambiguous` vs `.notFound` distinction so callers reject collisions cleanly.
    func resolve(_ query: String) -> Resolution {
        let exactKey = Self.normalizeExactKey(query)
        guard !exactKey.isEmpty else { return .notFound }
        let foldedKey = Self.normalizeFoldedKey(exactKey)

        let (current, ready): (Snapshot, Bool) = {
            lock.lock()
            defer { lock.unlock() }
            return (snapshot, hasCompletedIndexing)
        }()

        if !ready {
            startAsyncIndexing()
        }

        let initial = Self.lookupResolution(exactKey: exactKey, foldedKey: foldedKey, in: current)
        if initial != .notFound {
            return initial
        }

        // If startup indexing is still in flight on a cold call, perform a bounded synchronous
        // build once so localized app launches work immediately right after boot.
        if !ready {
            let built = Self.buildSnapshot(from: searchDirectories)
            applySnapshot(built)
            return Self.lookupResolution(exactKey: exactKey, foldedKey: foldedKey, in: built)
        }

        return .notFound
    }

    /// Resolves a user-spoken or localized app name / bundle identifier to an `IndexedApp`,
    /// prioritizing exact bundle/identity matches over localized names and returning `nil`
    /// on ambiguous collisions.
    func resolveApp(for query: String) -> IndexedApp? {
        if case .matched(let app) = resolve(query) {
            return app
        }
        return nil
    }

    /// Resolves an application URL via the localized index (rejecting ambiguous collisions).
    func resolveURL(for query: String) -> URL? {
        resolveApp(for: query)?.url
    }

    /// Returns up to `limit` unique installed app display names from standard
    /// macOS application directories for privacy-scoped STT vocabulary biasing
    /// (display names only — never filenames, document titles, or user paths).
    func installedAppDisplayNames(limit: Int = 250) -> [String] {
        guard limit > 0 else { return [] }
        let (current, ready): (Snapshot, Bool) = {
            lock.lock()
            defer { lock.unlock() }
            return (snapshot, hasCompletedIndexing)
        }()
        let snap: Snapshot
        if ready {
            snap = current
        } else {
            let built = Self.buildSnapshot(from: searchDirectories)
            applySnapshot(built)
            snap = built
        }
        var seen = Set<String>()
        var names: [String] = []
        names.reserveCapacity(min(snap.byBundleId.count, limit))
        for app in snap.byBundleId.values.sorted(by: { $0.canonicalName.localizedCaseInsensitiveCompare($1.canonicalName) == .orderedAscending }) {
            let clean = app.canonicalName.trimmingCharacters(in: .whitespacesAndNewlines)
            guard clean.count >= 2 && clean.count <= 60 else { continue }
            let key = clean.lowercased()
            if seen.insert(key).inserted {
                names.append(clean)
                if names.count >= limit { break }
            }
        }
        return names
    }

    /// Returns up to `limit` closest installed non-denylisted canonical app names
    /// for a failed lookup so the caller can return an actionable suggestion hint.
    func closestInstalledAppNames(for query: String, limit: Int = 4) -> [String] {
        guard limit > 0 else { return [] }
        let foldedQuery = Self.normalizeFoldedKey(Self.normalizeExactKey(query))
        guard !foldedQuery.isEmpty else { return [] }
        let queryTokens = Set(foldedQuery.split(separator: " ").map(String.init).filter { $0.count >= 3 })

        let (current, ready): (Snapshot, Bool) = {
            lock.lock()
            defer { lock.unlock() }
            return (snapshot, hasCompletedIndexing)
        }()
        let snap: Snapshot
        if ready {
            snap = current
        } else {
            let built = Self.buildSnapshot(from: searchDirectories)
            applySnapshot(built)
            snap = built
        }

        var uniqueByKey: [String: IndexedApp] = [:]
        for list in snap.byCanonicalExact.values {
            for app in list {
                if !app.bundleId.isEmpty && InputInjector.denylistedBundleIds.contains(app.bundleId) {
                    continue
                }
                let id = app.bundleId.isEmpty ? app.url.standardizedFileURL.path : app.bundleId.lowercased()
                uniqueByKey[id] = app
            }
        }

        var scored: [(name: String, score: Int)] = []
        for app in uniqueByKey.values {
            let name = app.canonicalName.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !name.isEmpty else { continue }
            let foldedName = Self.normalizeFoldedKey(Self.normalizeExactKey(name))
            guard !foldedName.isEmpty else { continue }

            let nameTokens = Set(foldedName.split(separator: " ").map(String.init))
            if !queryTokens.isEmpty && !queryTokens.isDisjoint(with: nameTokens) {
                scored.append((name, 0))
                continue
            }
            if foldedName.contains(foldedQuery) || foldedQuery.contains(foldedName) {
                scored.append((name, 1))
                continue
            }
            let dist = Self.levenshteinDistance(foldedQuery, foldedName)
            let maxAllowed = max(2, min(foldedQuery.count, foldedName.count) / 3)
            if dist <= maxAllowed {
                scored.append((name, 2 + dist))
            }
        }
        scored.sort { lhs, rhs in
            if lhs.score != rhs.score { return lhs.score < rhs.score }
            return lhs.name.localizedCaseInsensitiveCompare(rhs.name) == .orderedAscending
        }
        return Array(scored.prefix(limit).map(\.name))
    }

    /// Resolves an unambiguous, installed, non-denylisted application in the read-only
    /// speculative pre-open allowlist.
    func resolveAllowlistedPreopenApp(for query: String) -> IndexedApp? {
        guard let app = resolveApp(for: query) else { return nil }
        guard !app.bundleId.isEmpty else { return nil }
        guard app.bundleId != Bundle.main.bundleIdentifier else { return nil }
        guard !InputInjector.denylistedBundleIds.contains(app.bundleId) else { return nil }
        guard Self.preopenAllowlistedBundleIds.contains(app.bundleId) else { return nil }
        return app
    }

    // MARK: - Lookup Priority & Ambiguity Rejection

    private static func lookupResolution(
        exactKey: String,
        foldedKey: String,
        in snapshot: Snapshot
    ) -> Resolution {
        // Tier 1: Exact bundle identifier match.
        if let byId = snapshot.byBundleId[exactKey] {
            return .matched(byId)
        }

        // Tier 2: Exact canonical identity match (reject ambiguous collisions).
        if let canonical = snapshot.byCanonicalExact[exactKey], !canonical.isEmpty {
            return resolveCandidates(canonical)
        }
        if let canonicalFolded = snapshot.byCanonicalFolded[foldedKey], !canonicalFolded.isEmpty {
            return resolveCandidates(canonicalFolded)
        }

        // Tier 3: Exact localized InfoPlist.strings match (reject ambiguous collisions).
        if let localized = snapshot.byLocalizedExact[exactKey], !localized.isEmpty {
            return resolveCandidates(localized)
        }

        // Tier 4: Diacritic-folded localized match (reject ambiguous collisions).
        if let localizedFolded = snapshot.byLocalizedFolded[foldedKey], !localizedFolded.isEmpty {
            return resolveCandidates(localizedFolded)
        }

        // Tier 5: Multi-word / ASR-garbled qualifier fallback (e.g. "MacBook Notes",
        // "MacFood Notes", "Apple Calculator"). Only when the trailing token (>= 4 chars)
        // uniquely matches a single non-denylisted installed bundle; ambiguous collisions
        // are strictly rejected.
        let tokens = foldedKey.split(separator: " ").map(String.init)
        if tokens.count >= 2, let trailing = tokens.last, trailing.count >= 4 {
            if let matches = snapshot.byCanonicalFolded[trailing] ?? snapshot.byLocalizedFolded[trailing], !matches.isEmpty {
                let safeMatches = matches.filter { app in
                    app.bundleId.isEmpty || !InputInjector.denylistedBundleIds.contains(app.bundleId)
                }
                if !safeMatches.isEmpty {
                    return resolveCandidates(safeMatches)
                }
            }
        }

        return .notFound
    }

    private static func levenshteinDistance(_ a: String, _ b: String) -> Int {
        let s = Array(a)
        let t = Array(b)
        if s.isEmpty { return t.count }
        if t.isEmpty { return s.count }
        var prev = Array(0...t.count)
        var curr = Array(repeating: 0, count: t.count + 1)
        for i in 1...s.count {
            curr[0] = i
            for j in 1...t.count {
                let cost = s[i - 1] == t[j - 1] ? 0 : 1
                curr[j] = min(prev[j] + 1, curr[j - 1] + 1, prev[j - 1] + cost)
            }
            swap(&prev, &curr)
        }
        return prev[t.count]
    }

    /// Returns `.matched(app)` when unambiguous, `.ambiguous` when two or more distinct
    /// bundles share the same key, or `.notFound` if empty.
    private static func resolveCandidates(_ candidates: [IndexedApp]) -> Resolution {
        guard let first = candidates.first else { return .notFound }
        if candidates.count == 1 {
            return .matched(first)
        }
        let firstKey = first.bundleId.isEmpty ? first.url.standardizedFileURL.path : first.bundleId.lowercased()
        for other in candidates.dropFirst() {
            let otherKey = other.bundleId.isEmpty ? other.url.standardizedFileURL.path : other.bundleId.lowercased()
            if otherKey != firstKey {
                return .ambiguous
            }
        }
        return .matched(first)
    }

    // MARK: - Bundle & InfoPlist.strings Indexing

    private static func buildSnapshot(from directories: [URL]) -> Snapshot {
        var snapshot = Snapshot()
        var seenBundlePaths = Set<String>()
        let fm = FileManager.default

        for dir in directories {
            var isDir: ObjCBool = false
            guard fm.fileExists(atPath: dir.path, isDirectory: &isDir), isDir.boolValue else {
                continue
            }
            guard let topEntries = try? fm.contentsOfDirectory(
                at: dir,
                includingPropertiesForKeys: [.isDirectoryKey],
                options: [.skipsHiddenFiles]
            ) else {
                continue
            }

            for entry in topEntries {
                if entry.pathExtension.lowercased() == "app" {
                    indexAppBundle(at: entry, seenPaths: &seenBundlePaths, into: &snapshot)
                } else if (try? entry.resourceValues(forKeys: [.isDirectoryKey]).isDirectory) == true {
                    // Index one subdirectory level deep (e.g., `/Applications/Utilities` or vendor folders).
                    if let subEntries = try? fm.contentsOfDirectory(
                        at: entry,
                        includingPropertiesForKeys: nil,
                        options: [.skipsHiddenFiles]
                    ) {
                        for sub in subEntries where sub.pathExtension.lowercased() == "app" {
                            indexAppBundle(at: sub, seenPaths: &seenBundlePaths, into: &snapshot)
                        }
                    }
                }
            }
        }

        return snapshot
    }

    private static func indexAppBundle(
        at appURL: URL,
        seenPaths: inout Set<String>,
        into snapshot: inout Snapshot
    ) {
        let canonicalPath = appURL.standardizedFileURL.path
        guard seenPaths.insert(canonicalPath).inserted else { return }

        let fileStem = appURL.deletingPathExtension().lastPathComponent
            .trimmingCharacters(in: .whitespacesAndNewlines)
        guard !fileStem.isEmpty else { return }

        let contentsDir = appURL.appendingPathComponent("Contents", isDirectory: true)
        let infoPlistURL = contentsDir.appendingPathComponent("Info.plist", isDirectory: false)
        let infoDict = readPlistDictionary(at: infoPlistURL)

        let bundleId = (infoDict?["CFBundleIdentifier"] as? String)?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""

        var canonicalNames = Set<String>()
        canonicalNames.insert(fileStem)
        if let display = infoDict?["CFBundleDisplayName"] as? String {
            let trimmed = display.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty { canonicalNames.insert(trimmed) }
        }
        if let name = infoDict?["CFBundleName"] as? String {
            let trimmed = name.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty { canonicalNames.insert(trimmed) }
        }

        var localizedNames = Set<String>()
        let resourcesDir = contentsDir.appendingPathComponent("Resources", isDirectory: true)
        if let lprojDirs = try? FileManager.default.contentsOfDirectory(
            at: resourcesDir,
            includingPropertiesForKeys: nil,
            options: [.skipsHiddenFiles]
        ) {
            for lproj in lprojDirs where lproj.pathExtension.lowercased() == "lproj" {
                let stringsURL = lproj.appendingPathComponent("InfoPlist.strings", isDirectory: false)
                guard FileManager.default.fileExists(atPath: stringsURL.path),
                      let stringsDict = readPlistDictionary(at: stringsURL)
                else {
                    continue
                }
                if let locDisplay = stringsDict["CFBundleDisplayName"] as? String {
                    let trimmed = locDisplay.trimmingCharacters(in: .whitespacesAndNewlines)
                    if !trimmed.isEmpty { localizedNames.insert(trimmed) }
                }
                if let locName = stringsDict["CFBundleName"] as? String {
                    let trimmed = locName.trimmingCharacters(in: .whitespacesAndNewlines)
                    if !trimmed.isEmpty { localizedNames.insert(trimmed) }
                }
            }
        }

        let canonicalName = (infoDict?["CFBundleDisplayName"] as? String)?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .nilIfEmpty
            ?? (infoDict?["CFBundleName"] as? String)?
                .trimmingCharacters(in: .whitespacesAndNewlines)
                .nilIfEmpty
            ?? fileStem

        let indexed = IndexedApp(
            url: appURL,
            bundleId: bundleId,
            canonicalName: canonicalName,
            localizedNames: localizedNames
        )

        if !bundleId.isEmpty {
            let idKey = normalizeExactKey(bundleId)
            if snapshot.byBundleId[idKey] == nil {
                snapshot.byBundleId[idKey] = indexed
            }
        }

        for name in canonicalNames {
            let exact = normalizeExactKey(name)
            guard !exact.isEmpty else { continue }
            appendUnique(indexed, forKey: exact, into: &snapshot.byCanonicalExact)
            let folded = normalizeFoldedKey(exact)
            if !folded.isEmpty {
                appendUnique(indexed, forKey: folded, into: &snapshot.byCanonicalFolded)
            }
        }

        for loc in localizedNames {
            let exact = normalizeExactKey(loc)
            guard !exact.isEmpty else { continue }
            appendUnique(indexed, forKey: exact, into: &snapshot.byLocalizedExact)
            let folded = normalizeFoldedKey(exact)
            if !folded.isEmpty {
                appendUnique(indexed, forKey: folded, into: &snapshot.byLocalizedFolded)
            }
        }
    }

    private static func appendUnique(
        _ app: IndexedApp,
        forKey key: String,
        into map: inout [String: [IndexedApp]]
    ) {
        var list = map[key] ?? []
        let candidateId = app.bundleId.isEmpty ? app.url.standardizedFileURL.path : app.bundleId.lowercased()
        let alreadyPresent = list.contains { existing in
            let existingId = existing.bundleId.isEmpty ? existing.url.standardizedFileURL.path : existing.bundleId.lowercased()
            return existingId == candidateId
        }
        if !alreadyPresent {
            list.append(app)
            map[key] = list
        }
    }

    private static func readPlistDictionary(at url: URL) -> [String: Any]? {
        guard let data = try? Data(contentsOf: url), !data.isEmpty else {
            return nil
        }
        guard let obj = try? PropertyListSerialization.propertyList(
            from: data,
            options: [],
            format: nil
        ) as? [String: Any] else {
            return nil
        }
        return obj
    }

    static func normalizeExactKey(_ raw: String) -> String {
        var trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.lowercased().hasSuffix(".app") {
            trimmed = String(trimmed.dropLast(4)).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        let collapsed = trimmed
            .components(separatedBy: .whitespacesAndNewlines)
            .filter { !$0.isEmpty }
            .joined(separator: " ")
        return collapsed.lowercased()
    }

    static func normalizeFoldedKey(_ exactKey: String) -> String {
        exactKey.folding(options: [.diacriticInsensitive, .caseInsensitive], locale: Locale(identifier: "en_US_POSIX"))
    }
}

private extension String {
    var nilIfEmpty: String? {
        isEmpty ? nil : self
    }
}
