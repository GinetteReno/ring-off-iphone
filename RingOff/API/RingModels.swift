import Foundation

struct PushDevice: Codable, Equatable, Sendable {
    let token: String
    let environment: String
}

struct AuthStatus: Decodable, Sendable {
    let authRequired: Bool
    let authenticated: Bool

    enum CodingKeys: String, CodingKey {
        case authRequired = "auth_required"
        case authenticated
    }
}

struct RingCamera: Decodable, Identifiable, Hashable, Sendable {
    let id: String
    let name: String
    let stream: String
    let deviceID: String?
    let hasSnapshot: Bool

    enum CodingKeys: String, CodingKey {
        case id, name, stream
        case deviceID = "device_id"
        case hasSnapshot = "has_snapshot"
    }
}

struct CameraStatus: Equatable, Sendable {
    let batteryPercent: Int?
    let wifiDBm: Int?
    /// When the camera last reported these readings to Ring. A battery doorbell
    /// reports only when it wakes, so this can be hours old.
    let updated: Date?
}

struct RingSnapshot: Sendable {
    let data: Data
    /// From the Last-Modified header, when the server sends one.
    let taken: Date?
}

extension CameraStatus: Decodable {
    private enum CodingKeys: String, CodingKey {
        case battery = "battery_level"
        case signal = "wifi_signal"
        case updated = "last_update"
    }

    init(from decoder: Decoder) throws {
        let fields = try? decoder.container(keyedBy: CodingKeys.self)

        func reading(_ key: CodingKeys, unit: String, range: ClosedRange<Double>) -> Int? {
            guard let fields else { return nil }
            let value: Double?
            if let number = try? fields.decode(Double.self, forKey: key) {
                value = number
            } else if let text = try? fields.decode(String.self, forKey: key) {
                var number = text.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                if number.hasSuffix(unit) { number.removeLast(unit.count) }
                value = Double(number.trimmingCharacters(in: .whitespacesAndNewlines))
            } else {
                return nil
            }
            guard let value, value.isFinite, range.contains(value) else { return nil }
            return Int(value.rounded())
        }

        batteryPercent = reading(.battery, unit: "%", range: 0...100)
        wifiDBm = reading(.signal, unit: "dbm", range: -127 ... -1)
        updated = fields.flatMap { try? $0.decode(Date.self, forKey: .updated) }
    }
}

struct RingRecording: Decodable, Identifiable, Hashable, Sendable {
    let deviceID: String
    let filename: String
    let created: Date
    let kind: String
    let size: Int64

    var id: String { "\(deviceID)/\(filename)" }

    enum CodingKeys: String, CodingKey {
        case deviceID = "device_id"
        case filename, created, kind, size
    }
}

/// The part of Ring Off's settings the app reads. The app never writes settings:
/// Ring Off replaces all of them at once on save.
struct RingRecordingSettings: Decodable, Sendable {
    /// Ring Off removes clips older than this many days; 0 keeps them.
    let retentionDays: Int?

    enum CodingKeys: String, CodingKey {
        case retentionDays = "retention_days"
    }

    init(from decoder: Decoder) throws {
        let fields = try decoder.container(keyedBy: CodingKeys.self)
        retentionDays = (try? fields.decodeIfPresent(Int.self, forKey: .retentionDays)) ?? nil
    }
}

enum RingAPIError: LocalizedError {
    case invalidServerURL
    case invalidResponse
    case unauthorized
    case rejected(status: Int, detail: String?)

    var errorDescription: String? {
        switch self {
        case .invalidServerURL:
            return "Enter the HTTP or HTTPS address of your Ring Off server."
        case .invalidResponse:
            return "This address didn’t return a Ring Off response. Check the server address."
        case .unauthorized:
            return "Sign in to Ring Off to continue."
        case let .rejected(status, detail):
            return detail ?? "The server returned an error (HTTP \(status))."
        }
    }
}
