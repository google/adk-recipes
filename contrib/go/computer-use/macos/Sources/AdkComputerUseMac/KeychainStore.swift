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

import CryptoKit
import Foundation
import Security

struct PairingCredentials: Codable, Equatable, Sendable {
    let hostId: String
    let secret: String

    enum CodingKeys: String, CodingKey {
        case hostId = "host_id"
        case secret
    }
}

enum KeychainError: Error, LocalizedError {
    case encodingFailed
    case decodingFailed
    case unexpectedStatus(OSStatus)

    var errorDescription: String? {
        switch self {
        case .encodingFailed:
            return "Failed to encode pairing credentials for Keychain storage."
        case .decodingFailed:
            return "Failed to decode pairing credentials from Keychain."
        case .unexpectedStatus(let status):
            if let message = SecCopyErrorMessageString(status, nil) as String? {
                return "Keychain error (\(status)): \(message)"
            }
            return "Keychain error (\(status))."
        }
    }
}

final class KeychainStore: Sendable {
    private let service: String

    init(service: String = "com.google.adk.computer-use.mac") {
        self.service = service
    }

    static func normalizedAccount(for serverURL: URL) -> String {
        let scheme = (serverURL.scheme ?? "http").lowercased()
        let host = (serverURL.host ?? "127.0.0.1").lowercased()
        let defaultPort = (scheme == "https") ? 443 : 80
        let port = serverURL.port ?? defaultPort
        return "\(scheme)://\(host):\(port)"
    }

    func save(_ credentials: PairingCredentials, for serverURL: URL) throws {
        guard let payload = try? JSONEncoder().encode(credentials) else {
            throw KeychainError.encodingFailed
        }
        let account = Self.normalizedAccount(for: serverURL)

        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]

        var addItem = query
        addItem[kSecValueData as String] = payload
        addItem[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly

        let status = SecItemAdd(addItem as CFDictionary, nil)
        if status == errSecSuccess {
            return
        }
        if status == errSecDuplicateItem {
            let attributesToUpdate: [String: Any] = [
                kSecValueData as String: payload,
                kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
            ]
            let updateStatus = SecItemUpdate(query as CFDictionary, attributesToUpdate as CFDictionary)
            guard updateStatus == errSecSuccess else {
                throw KeychainError.unexpectedStatus(updateStatus)
            }
            return
        }
        throw KeychainError.unexpectedStatus(status)
    }

    func load(for serverURL: URL) throws -> PairingCredentials? {
        let account = Self.normalizedAccount(for: serverURL)
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]

        var item: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &item)
        if status == errSecItemNotFound {
            return nil
        }
        guard status == errSecSuccess else {
            throw KeychainError.unexpectedStatus(status)
        }
        guard let data = item as? Data,
              let credentials = try? JSONDecoder().decode(PairingCredentials.self, from: data)
        else {
            throw KeychainError.decodingFailed
        }
        return credentials
    }

    func delete(for serverURL: URL) throws {
        let account = Self.normalizedAccount(for: serverURL)
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        let status = SecItemDelete(query as CFDictionary)
        if status == errSecSuccess || status == errSecItemNotFound {
            return
        }
        throw KeychainError.unexpectedStatus(status)
    }

    static func signChallenge(_ challenge: String, secret: String, hostId: String = "") -> String {
        let payload = "\(hostId):\(challenge)"
        let key = SymmetricKey(data: Data(secret.utf8))
        let mac = HMAC<SHA256>.authenticationCode(for: Data(payload.utf8), using: key)
        return mac.map { String(format: "%02x", $0) }.joined()
    }
}
