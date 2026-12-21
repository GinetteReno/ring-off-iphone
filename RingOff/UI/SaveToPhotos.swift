import Photos
import SwiftUI

/// Saves Ring Off clips to the photo library with add-only access. One clip at
/// a time; the home screen and the clip player show the same progress.
@MainActor
final class ClipSaver: ObservableObject {
    enum Phase: Equatable {
        case downloading(Double)
        case adding
        case saved
    }

    struct Failure: Identifiable {
        let id = UUID()
        let message: String
        let offersSettings: Bool
    }

    @Published private(set) var phase: Phase?
    @Published var failure: Failure?
    private var work: Task<Void, Never>?

    var busy: Bool { work != nil }

    func save(_ clip: RingRecording, from library: CameraLibrary) {
        guard work == nil else { return }
        failure = nil
        phase = .downloading(0)
        work = Task {
            let outcome = await Self.run(clip, api: library.api, progress: { fraction in
                Task { @MainActor in
                    guard case let .downloading(shown)? = self.phase,
                          fraction - shown >= 0.01 || fraction >= 1 else { return }
                    self.phase = .downloading(fraction)
                }
            }, adding: {
                Task { @MainActor in self.phase = .adding }
            })
            work = nil
            switch outcome {
            case .saved:
                phase = .saved
                AccessibilityNotification.Announcement("Saved to Photos").post()
                try? await Task.sleep(for: .seconds(2.5))
                if phase == .saved { phase = nil }
            case .cancelled:
                phase = nil
            case .denied:
                phase = nil
                failure = Failure(message: "Ring Off isn’t allowed to add clips to your photo library. You can allow it in Settings.",
                                  offersSettings: true)
            case .download(let error):
                phase = nil
                if case RingAPIError.rejected(404, _) = error {
                    failure = Failure(message: "This clip is no longer on your Ring Off server.", offersSettings: false)
                    await library.refreshRecordings()
                } else {
                    failure = Failure(message: "The clip couldn’t be downloaded. " + library.describe(error), offersSettings: false)
                }
            case .photos:
                phase = nil
                // For example a clip that is still being recorded and has no index yet.
                failure = Failure(message: "Photos couldn’t save this clip. The file may be damaged or still being recorded.",
                                  offersSettings: false)
            }
        }
    }

    func cancel() { work?.cancel() }

    private enum Outcome {
        case saved, cancelled, denied
        case download(Error)
        case photos(Error)
    }

    private nonisolated static func run(_ clip: RingRecording, api: RingAPI,
                                        progress: @escaping @Sendable (Double) -> Void,
                                        adding: @Sendable () -> Void) async -> Outcome {
        // Ask first so a refusal doesn't cost a 30 MB download.
        let access = await PHPhotoLibrary.requestAuthorization(for: .addOnly)
        guard access == .authorized || access == .limited else { return .denied }
        let file: URL
        do {
            file = try await api.downloadClip(clip, progress: progress)
        } catch {
            return Task.isCancelled || (error as? URLError)?.code == .cancelled ? .cancelled : .download(error)
        }
        defer { try? FileManager.default.removeItem(at: file) }
        if Task.isCancelled { return .cancelled }
        adding()
        do {
            try await PHPhotoLibrary.shared().performChanges {
                let options = PHAssetResourceCreationOptions()
                options.originalFilename = clip.filename
                PHAssetCreationRequest.forAsset().addResource(with: .video, fileURL: file, options: options)
            }
            return .saved
        } catch {
            return .photos(error)
        }
    }
}

/// The download progress, the "Saved" confirmation and the failure alert.
struct ClipSaveStatus: ViewModifier {
    @ObservedObject var saver: ClipSaver
    /// Off while another screen covers this one, so only one alert appears.
    var active = true
    @Environment(\.openURL) private var openURL

    func body(content: Content) -> some View {
        content
            .overlay(alignment: .bottom) {
                if active, let phase = saver.phase {
                    status(phase)
                        .padding(.bottom, 12)
                        .transition(.move(edge: .bottom).combined(with: .opacity))
                }
            }
            .animation(.default, value: saver.phase)
            .alert("Couldn’t Save to Photos", isPresented: Binding(
                get: { active && saver.failure != nil },
                set: { if !$0 { saver.failure = nil } }
            ), presenting: saver.failure) { failure in
                if failure.offersSettings {
                    Button("Open Settings") {
                        if let url = URL(string: UIApplication.openSettingsURLString) { openURL(url) }
                    }
                }
                Button("OK", role: .cancel) {}
            } message: { failure in
                Text(failure.message)
            }
    }

    @ViewBuilder private func status(_ phase: ClipSaver.Phase) -> some View {
        HStack(spacing: 12) {
            switch phase {
            case .downloading(let fraction):
                ProgressView(value: fraction).progressViewStyle(.circular)
                Text("Downloading clip… \(fraction.formatted(.percent.precision(.fractionLength(0))))")
                    .monospacedDigit()
                Button("Cancel") { saver.cancel() }
            case .adding:
                ProgressView()
                Text("Adding to Photos…")
            case .saved:
                Image(systemName: "checkmark.circle.fill").foregroundStyle(.green)
                Text("Saved to Photos")
            }
        }
        .font(.callout.weight(.medium))
        .padding(.horizontal, 16)
        .padding(.vertical, 10)
        .background(.regularMaterial, in: Capsule())
        .shadow(radius: 4, y: 2)
        .accessibilityElement(children: .contain)
    }
}
