import SwiftUI

struct RingPushSettingsView: View {
    @ObservedObject private var push = RingPush.shared
    @Environment(\.openURL) private var openURL

    var body: some View {
        Form {
            Section {
                switch push.state {
                case .off:
                    enableButton
                case .checking: ProgressView("Checking server…")
                case .asking: ProgressView("Waiting for permission…")
                case .registering: ProgressView("Registering with Apple…")
                case .saving: ProgressView("Registering this iPhone…")
                case .disabling: ProgressView("Turning off notifications…")
                case .enabled:
                    Label("Notifications enabled", systemImage: "bell.badge.fill")
                    disableButton
                case .denied:
                    Text("Allow Ring Off notifications in iPhone Settings.")
                    Button("Open iPhone Settings") {
                        if let url = URL(string: UIApplication.openSettingsURLString) { openURL(url) }
                    }
                case .passwordRequired:
                    Text("Set a password on your Ring Off server, then sign in to enable iPhone notifications.")
                case .failed(let message):
                    Text(message)
                    enableButton
                    if push.optedIn { disableButton }
                }
            }
        }
        .navigationTitle("Notifications")
        .navigationBarTitleDisplayMode(.inline)
    }

    private var enableButton: some View {
        Button("Enable notifications") { Task { await push.enable() } }
    }

    private var disableButton: some View {
        Button("Turn off notifications", role: .destructive) { push.disable() }
    }
}
