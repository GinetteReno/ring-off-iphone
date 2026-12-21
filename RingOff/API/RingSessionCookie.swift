import Foundation
import Security

/// Ring Off returns a host-wide session cookie. Scope the saved copy to this
/// particular installation, including its scheme, port and reverse-proxy path.
struct RingSessionCookie {
    static let name = "ring_session"

    private struct Saved: Codable {
        let token: String
        let expiry: Date
    }

    let server: URL

    private var query: [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: "RingOff.ServerSession",
            kSecAttrAccount as String: server.absoluteString
        ]
    }

    func restore(into storage: HTTPCookieStorage) {
        var read = query
        read[kSecReturnData as String] = true
        read[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: CFTypeRef?
        guard SecItemCopyMatching(read as CFDictionary, &result) == errSecSuccess,
              let data = result as? Data,
              let saved = try? JSONDecoder().decode(Saved.self, from: data),
              let host = server.host else { return }
        guard saved.expiry > Date() else {
            remove()
            return
        }

        var properties: [HTTPCookiePropertyKey: Any] = [
            .name: Self.name,
            .value: saved.token,
            .domain: host,
            // Match Set-Cookie from /api/app/login so signing in again replaces
            // this restored cookie, including behind a reverse-proxy prefix.
            .path: "/",
            .expires: saved.expiry,
            .originURL: server
        ]
        if server.scheme == "https" { properties[.secure] = "TRUE" }
        if let cookie = HTTPCookie(properties: properties) { storage.setCookie(cookie) }
    }

    func save(_ cookie: HTTPCookie) {
        guard let expiry = cookie.expiresDate,
              let data = try? JSONEncoder().encode(Saved(token: cookie.value, expiry: expiry)) else {
            return
        }
        let values: [String: Any] = [
            kSecValueData as String: data,
            kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        ]
        if SecItemUpdate(query as CFDictionary, values as CFDictionary) == errSecItemNotFound {
            let item = query.merging(values) { _, value in value }
            SecItemAdd(item as CFDictionary, nil)
        }
    }

    func remove() {
        SecItemDelete(query as CFDictionary)
    }
}
