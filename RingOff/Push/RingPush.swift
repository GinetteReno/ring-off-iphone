import Foundation
import Security
import SwiftUI
import UIKit
import UserNotifications

struct PushRoute: Identifiable, Equatable {
    let id = UUID()
    let cameraID: String?
}

private enum PushReceipt {
    private static var service: String { (Bundle.main.bundleIdentifier ?? "RingOff") + ".push" }

    private static func item(_ account: String) -> [String: Any] {
        [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service,
         kSecAttrAccount as String: account]
    }

    // This identifies the last successful registration for conditional removal.
    // New registrations always use the current token supplied by Apple.
    static func lastDevice(on server: URL) -> PushDevice? {
        var query = item(server.absoluteString)
        query[kSecReturnData as String] = true
        var result: CFTypeRef?
        guard SecItemCopyMatching(query as CFDictionary, &result) == errSecSuccess,
              let data = result as? Data else { return nil }
        return try? JSONDecoder().decode(PushDevice.self, from: data)
    }

    static func remember(_ device: PushDevice, on server: URL) {
        guard let data = try? JSONEncoder().encode(device) else { return }
        let query = item(server.absoluteString)
        let values: [String: Any] = [
            kSecValueData as String: data,
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        ]
        if SecItemUpdate(query as CFDictionary, values as CFDictionary) == errSecItemNotFound {
            SecItemAdd(query.merging(values) { _, new in new } as CFDictionary, nil)
        }
        // Earlier builds kept a separate relay password under this account.
        SecItemDelete(item("pairing") as CFDictionary)
    }

    static func forget(_ server: URL) {
        SecItemDelete(item(server.absoluteString) as CFDictionary)
    }
}

@MainActor
final class RingPush: ObservableObject {
    enum State: Equatable {
        case off, checking, asking, registering, saving, enabled, disabling, denied, passwordRequired
        case failed(String)
    }

    static let shared = RingPush()
    @Published private(set) var pendingRoute: PushRoute?
    @Published private(set) var state = State.off

    private let preferencesKey = "RingOff.notificationsByServer"
    private var preferences: [String: Bool] {
        get { UserDefaults.standard.dictionary(forKey: preferencesKey) as? [String: Bool] ?? [:] }
        set { UserDefaults.standard.set(newValue, forKey: preferencesKey) }
    }
    private var api: RingAPI?
    private var latestDevice: PushDevice?
    private var syncTask: Task<Void, Never>?
    private var revision = 0

    func consume(_ route: PushRoute) {
        if pendingRoute == route { pendingRoute = nil }
    }

    func tapped(cameraID: String?) {
        pendingRoute = PushRoute(cameraID: cameraID)
    }

    func connect(to api: RingAPI, passwordProtected: Bool) {
        self.api = api
        latestDevice = nil
        revision += 1
        state = passwordProtected ? .off : .passwordRequired
    }

    func disconnect(removingRegistration: Bool) {
        guard let api else { return }
        revision += 1
        self.api = nil
        if removingRegistration {
            if preferences[api.baseURL.absoluteString] == true {
                preferences[api.baseURL.absoluteString] = false
                removeDevice(from: api)
            }
            pendingRoute = nil
            UNUserNotificationCenter.current().removeAllDeliveredNotifications()
        }
        latestDevice = nil
        state = .off
    }

    /// Called on foreground entry after Ring Off sign-in. Probe before the first
    /// system prompt so installations without native push can still open normally.
    func refreshRegistration() async {
        guard let api, state != .passwordRequired, state != .checking, state != .asking,
              state != .saving, state != .disabling else { return }
        switch preferences[api.baseURL.absoluteString] {
        case false: return
        case nil: await enable()
        default:
            let settings = await UNUserNotificationCenter.current().notificationSettings()
            guard self.api === api, preferences[api.baseURL.absoluteString] == true else { return }
            switch settings.authorizationStatus {
            case .authorized, .provisional, .ephemeral: register()
            case .denied: state = .denied
            case .notDetermined: await enable()
            @unknown default: break
            }
        }
    }

    func enable() async {
        guard let api, state != .checking, state != .asking, state != .disabling,
              state != .passwordRequired else { return }
        let current = revision
        state = .checking
        do {
            try await api.checkPushSupport()
            guard self.api === api, revision == current else { return }
            preferences[api.baseURL.absoluteString] = true
            state = .asking
            let allowed = try await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound])
            guard self.api === api, revision == current else { return }
            if allowed { register() } else { state = .denied }
        } catch {
            guard self.api === api, revision == current else { return }
            state = .failed(message(for: error))
        }
    }

    private func register() {
        if state != .enabled { state = .registering }
        UIApplication.shared.registerForRemoteNotifications()
    }

    func registrationFailed(_ error: Error) {
        guard let api, preferences[api.baseURL.absoluteString] == true else { return }
        state = .failed("Apple registration failed. " + error.localizedDescription)
    }

    func registered(_ data: Data) {
        guard let api, preferences[api.baseURL.absoluteString] == true,
              state != .passwordRequired, state != .disabling, !data.isEmpty else { return }
        #if targetEnvironment(simulator)
        let environment = "sandbox"
        #else
        let setting = Bundle.main.object(forInfoDictionaryKey: "RingPushEnvironment") as? String
        let environment = setting == "development" ? "sandbox" : "production"
        #endif
        let device = PushDevice(token: data.map { String(format: "%02x", $0) }.joined(),
                                environment: environment)
        guard !(state == .saving && latestDevice == device) else { return }
        latestDevice = device
        revision += 1
        let current = revision
        state = .saving
        let previous = syncTask
        syncTask = Task {
            await previous?.value
            guard self.api === api, revision == current else { return }
            do {
                try await api.sendPushRequest(api.pushRequest(for: device, removing: false))
                PushReceipt.remember(device, on: api.baseURL)
                guard self.api === api, revision == current else { return }
                state = .enabled
            } catch {
                guard self.api === api, revision == current else { return }
                state = .failed(message(for: error))
            }
        }
    }

    func disable() {
        guard let api else { return }
        revision += 1
        preferences[api.baseURL.absoluteString] = false
        state = .disabling
        removeDevice(from: api)
    }

    private func removeDevice(from api: RingAPI) {
        var devices = [PushDevice]()
        if let saved = PushReceipt.lastDevice(on: api.baseURL) { devices.append(saved) }
        if let latestDevice, !devices.contains(latestDevice) { devices.append(latestDevice) }
        let requests = devices.compactMap { try? api.pushRequest(for: $0, removing: true) }
        let current = revision
        let previous = syncTask
        syncTask = Task {
            await previous?.value
            do {
                for request in requests { try await api.sendPushRequest(request) }
                PushReceipt.forget(api.baseURL)
                guard self.api === api, revision == current else { return }
                latestDevice = nil
                state = .off
            } catch {
                guard self.api === api, revision == current else { return }
                preferences[api.baseURL.absoluteString] = true
                state = .failed("Couldn’t remove this iPhone. " + message(for: error))
            }
        }
    }

    private func message(for error: Error) -> String {
        switch error {
        case RingAPIError.unauthorized:
            return "Sign in to your Ring Off server again to enable notifications."
        case RingAPIError.rejected(403, _):
            return "Your Ring Off server requires an authenticated session for notifications."
        case RingAPIError.rejected(200, _), RingAPIError.rejected(404, _), RingAPIError.rejected(405, _):
            return "iPhone notifications aren’t available on this Ring Off server."
        default: return error.localizedDescription
        }
    }

    var optedIn: Bool {
        guard let api else { return false }
        return preferences[api.baseURL.absoluteString] == true
    }
}

final class RingPushDelegate: NSObject, UIApplicationDelegate, UNUserNotificationCenterDelegate {
    func application(_ application: UIApplication,
                     didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil) -> Bool {
        UNUserNotificationCenter.current().delegate = self
        return true
    }

    func application(_ application: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken token: Data) {
        RingPush.shared.registered(token)
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: Error) {
        RingPush.shared.registrationFailed(error)
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter,
                                            willPresent notification: UNNotification) async -> UNNotificationPresentationOptions {
        [.banner, .list, .sound]
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter,
                                            didReceive response: UNNotificationResponse) async {
        guard response.actionIdentifier == UNNotificationDefaultActionIdentifier else { return }
        let cameraID = response.notification.request.content.userInfo["camera_id"] as? String
        await RingPush.shared.tapped(cameraID: cameraID)
    }
}
