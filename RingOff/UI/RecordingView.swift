import AVKit
import SwiftUI

struct RecordingView: View {
    let recording: RingRecording
    let library: CameraLibrary
    @ObservedObject private var saver: ClipSaver
    @Environment(\.dismiss) private var dismiss
    @State private var player: AVPlayer?
    @State private var failure: String?
    @State private var attempt = 0
    @State private var confirmingDelete = false

    init(recording: RingRecording, library: CameraLibrary) {
        self.recording = recording
        self.library = library
        saver = library.saver
    }

    var body: some View {
        NavigationStack {
            VStack(spacing: 0) {
                Group {
                    if let failure {
                        LibraryPlaceholder(title: "Clip unavailable", icon: "film",
                                           message: failure) { attempt += 1 }
                    } else if let player, let item = player.currentItem {
                        VideoPlayer(player: player)
                            .onReceive(item.publisher(for: \.status)) { status in
                                if status == .failed {
                                    failure = player.currentItem?.error?.localizedDescription ?? "Ring Off could not play this clip."
                                }
                            }
                    } else { ProgressView("Opening clip…") }
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                HStack {
                    VStack(alignment: .leading, spacing: 5) {
                        Text(library.name(for: recording.deviceID)).font(.headline)
                        Text(recording.created.formatted(date: .abbreviated, time: .standard))
                            .font(.subheadline).foregroundStyle(.secondary)
                    }
                    Spacer()
                }
                .padding()
            }
            .background(.black)
            .navigationTitle(recording.eventTitle).navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button { dismiss() } label: { Image(systemName: "xmark") }
                        .accessibilityLabel("Close recording")
                }
                ToolbarItem(placement: .primaryAction) {
                    Button { saver.save(recording, from: library) } label: { Image(systemName: "square.and.arrow.down") }
                        .accessibilityLabel("Save to Photos")
                        .disabled(saver.busy)
                }
                ToolbarItem(placement: .primaryAction) {
                    Button(role: .destructive) { confirmingDelete = true } label: { Image(systemName: "trash") }
                        .accessibilityLabel("Delete clip")
                        .confirmationDialog("Delete this clip?", isPresented: $confirmingDelete, titleVisibility: .visible) {
                            Button("Delete Clip", role: .destructive) {
                                player?.pause()
                                library.delete([recording])
                                dismiss()
                            }
                        } message: {
                            Text("It is removed from your Ring Off server. This can’t be undone.")
                        }
                }
            }
        }
        .modifier(ClipSaveStatus(saver: saver))
        .preferredColorScheme(.dark)
        .task(id: attempt) {
            failure = nil
            player?.pause()
            let item = library.api.playerItem(for: recording)
            let next = AVPlayer(playerItem: item)
            try? AVAudioSession.sharedInstance().setCategory(.playback, mode: .moviePlayback)
            player = next
            next.play()
        }
        .onDisappear {
            player?.pause()
            player?.replaceCurrentItem(with: nil)
            player = nil
            try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
        }
    }
}
