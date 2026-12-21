import AVFAudio
import SwiftUI

struct LiveView: View {
    let camera: RingCamera
    @ObservedObject var library: CameraLibrary
    @EnvironmentObject private var connection: ServerConnection
    @Environment(\.dismiss) private var dismiss
    @Environment(\.openURL) private var openURL
    @Environment(\.scenePhase) private var scenePhase
    @StateObject private var call = IntercomCall()
    @AppStorage("liveSoundOn") private var soundOn = true
    @State private var hasSound = false

    var body: some View {
        NavigationStack {
            LiveCameraPlayer(request: library.api.liveRequest(for: camera),
                             streamRequest: library.api.liveSocketRequest(for: camera),
                             // During Talk the intercom plays the visitor through its echo canceller.
                             muted: !soundOn || call.phase.inCall, callActive: call.phase.inCall,
                             onAuthenticationRequired: {
                call.end()
                connection.requireLogin(for: library.id)
            }, onFrame: { library.rememberLiveFrame($0, for: camera) }, onSound: { hasSound = $0 })
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(.black)
            .overlay(alignment: .topLeading) {
                CameraStatusOverlay(status: library.status(for: camera)).padding(10)
            }
            .overlay(alignment: .topTrailing) {
                if hasSound { soundButton.padding(10) }
            }
            .safeAreaInset(edge: .bottom, spacing: 0) { talkControls }
            .navigationTitle(camera.name).navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button {
                        call.end()
                        dismiss()
                    } label: { Image(systemName: "xmark") }
                    .accessibilityLabel("Close live view")
                }
            }
        }
        .preferredColorScheme(.dark)
        .onDisappear { call.end() }
        .onChange(of: scenePhase) { _, phase in
            if phase == .background { call.end() }
        }
        .onReceive(NotificationCenter.default.publisher(for: AVAudioSession.interruptionNotification)
            .receive(on: RunLoop.main)) { note in
                let raw = note.userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt
                if raw == AVAudioSession.InterruptionType.began.rawValue { call.interrupted() }
        }
        .onReceive(NotificationCenter.default.publisher(for: AVAudioSession.routeChangeNotification)
            .receive(on: RunLoop.main)) { note in
                let reason = note.userInfo?[AVAudioSessionRouteChangeReasonKey] as? UInt
                if call.phase == .talking,
                   reason == AVAudioSession.RouteChangeReason.oldDeviceUnavailable.rawValue ||
                    reason == AVAudioSession.RouteChangeReason.noSuitableRouteForCategory.rawValue {
                    call.interrupted()
                }
        }
        .onReceive(NotificationCenter.default.publisher(for: AVAudioSession.mediaServicesWereResetNotification)
            .receive(on: RunLoop.main)) { _ in call.interrupted() }
    }

    private var soundButton: some View {
        let audible = soundOn && !call.phase.inCall
        return Button { soundOn.toggle() } label: {
            Image(systemName: audible ? "speaker.wave.2.fill" : "speaker.slash.fill")
                .font(.body.weight(.semibold))
                .frame(width: 40, height: 40)
                .background(.black.opacity(0.55), in: Circle())
        }
        .foregroundStyle(.white)
        .disabled(call.phase.inCall)
        .accessibilityLabel(soundOn ? "Mute live sound" : "Play live sound")
    }

    private var talkControls: some View {
        VStack(spacing: 12) {
            switch call.phase {
            case .idle:
                if camera.deviceID == nil { Text("Talk is unavailable for this camera.") }
            case .permission: Text("Waiting for microphone access…")
            case .connecting: Text("Connecting to the doorbell…")
            case .talking: Label("Talking", systemImage: "waveform")
            case .denied:
                Text(IntercomError.denied.localizedDescription)
                Button("Open Settings") {
                    if let url = URL(string: UIApplication.openSettingsURLString) { openURL(url) }
                }
            case .failed(let message): Text(message)
            }
            if call.phase.inCall {
                Button { call.end() } label: {
                    Label("End call", systemImage: "phone.down.fill").frame(minWidth: 118)
                }
                .tint(.red)
            } else if camera.deviceID != nil && call.phase != .denied {
                Button { call.start(api: library.api, camera: camera) } label: {
                    Label("Talk", systemImage: "mic.fill").frame(minWidth: 118)
                }
            }
        }
        .font(.callout)
        .multilineTextAlignment(.center)
        .buttonStyle(.borderedProminent)
        .controlSize(.large)
        .padding()
        .frame(maxWidth: .infinity)
        .background(.black)
    }
}
