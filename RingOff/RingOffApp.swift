import SwiftUI

@main
struct RingOffApp: App {
    @UIApplicationDelegateAdaptor(RingPushDelegate.self) private var pushDelegate
    @StateObject private var connection = ServerConnection()

    var body: some Scene {
        WindowGroup {
            Group {
                if let library = connection.library {
                    HomeView(library: library).id(library.id)
                } else if connection.restoring {
                    ProgressView("Connecting to Ring Off…")
                } else {
                    ConnectionView()
                }
            }
            .environmentObject(connection)
            .tint(.indigo)
            .task { await connection.restore() }
        }
    }
}

@MainActor
final class ServerConnection: ObservableObject {
    private static let savedAddress = "RingOff.serverAddress"
    private static var initialAddress: String {
        UserDefaults.standard.string(forKey: savedAddress)
            ?? (Bundle.main.object(forInfoDictionaryKey: "RingOffDefaultServerURL") as? String)
            ?? ""
    }
    @Published var address = initialAddress
    @Published private(set) var library: CameraLibrary?
    @Published private(set) var restoring = !initialAddress.isEmpty
    @Published private(set) var busy = false
    @Published private(set) var needsPassword = false
    @Published private(set) var errorMessage: String?
    private var triedRestore = false

    func restore() async {
        guard !triedRestore else { return }
        triedRestore = true
        if restoring { await connect(password: "") }
        restoring = false
    }

    func connect(password: String) async {
        guard !busy else { return }
        busy = true
        errorMessage = nil
        defer { busy = false }
        do {
            let url = try RingAPI.serverURL(from: address)
            let api = RingAPI(baseURL: url)
            let status = try await api.authStatus()
            if status.authRequired && !status.authenticated {
                needsPassword = true
                guard !password.isEmpty else { return }
                try await api.login(password: password)
            }
            address = url.absoluteString
            UserDefaults.standard.set(address, forKey: Self.savedAddress)
            needsPassword = false
            RingPush.shared.connect(to: api, passwordProtected: status.authRequired)
            library = CameraLibrary(api: api)
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    func editAddress() {
        needsPassword = false
        errorMessage = nil
    }

    func changeServer() {
        RingPush.shared.disconnect(removingRegistration: true)
        library?.api.forgetSession()
        library = nil
        needsPassword = false
        errorMessage = nil
        UserDefaults.standard.removeObject(forKey: Self.savedAddress)
    }

    func requireLogin(for id: UUID) {
        guard library?.id == id else { return }
        RingPush.shared.disconnect(removingRegistration: false)
        // Keep the chosen address and the user's notification preference while
        // the same server asks for a fresh password.
        library?.api.forgetSession()
        library = nil
        needsPassword = true
        errorMessage = "Your session expired. Sign in to Ring Off again."
    }
}
