import SwiftUI

/// The camera previews at the top of the home list, one row each.
struct CameraRows: View {
    @ObservedObject var library: CameraLibrary
    /// The events half shows the only spinner while nothing has loaded yet.
    let showsLoading: Bool
    let select: (RingCamera) -> Void

    var body: some View {
        Group {
            if let error = library.cameraError {
                if library.cameras.isEmpty {
                    LibraryNotice(title: "Cameras unavailable", icon: "wifi.exclamationmark",
                                  message: error, retry: library.refreshCameras)
                } else {
                    Label(error, systemImage: "exclamationmark.circle").font(.callout)
                }
            } else if library.cameras.isEmpty {
                if library.loadedCameras {
                    LibraryNotice(title: "No cameras yet", icon: "video",
                                  message: "Cameras appear here after Ring Off discovers them.", retry: library.refreshCameras)
                } else if showsLoading {
                    ProgressView("Loading cameras…").frame(maxWidth: .infinity)
                }
            }
        }
        .listRowSeparator(.hidden)
        .selectionDisabled()
        ForEach(library.cameras) { camera in
            Button { select(camera) } label: {
                VStack(alignment: .leading, spacing: 10) {
                    CameraPreview(camera: camera, library: library)
                    Text(camera.name).font(.title3.weight(.semibold))
                        .foregroundStyle(.primary)
                }
            }
            .buttonStyle(.plain)
            .listRowSeparator(.hidden)
            .listRowInsets(EdgeInsets(top: 8, leading: 16, bottom: 14, trailing: 16))
            .selectionDisabled()
            .accessibilityLabel("Watch " + camera.name + " live")
            .accessibilityValue([CameraStatusOverlay.spokenReadings(library.status(for: camera)),
                                 PictureAge.spoken(library.picture(for: camera))]
                .filter { !$0.isEmpty }.joined(separator: ", "))
        }
    }
}

/// A compact empty or error state that sits in the list instead of over it.
struct LibraryNotice: View {
    let title: String
    let icon: String
    let message: String
    var retry: (() async -> Void)? = nil

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Label(title, systemImage: icon).font(.headline)
            Text(message).font(.callout).foregroundStyle(.secondary)
            if let retry {
                Button("Try again") { Task { await retry() } }
                    .buttonStyle(.bordered).controlSize(.small)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.vertical, 6)
        .accessibilityElement(children: .combine)
    }
}

private struct CameraPreview: View {
    let camera: RingCamera
    // CameraLibrary refreshes the pictures and keeps the old one until a new one arrives.
    @ObservedObject var library: CameraLibrary

    var body: some View {
        let picture = library.picture(for: camera)
        Color(red: 0.125, green: 0.15, blue: 0.21)
            .aspectRatio(16 / 9, contentMode: .fit)
            .overlay {
                if let picture {
                    GeometryReader { proxy in
                        Image(uiImage: picture.image).resizable().scaledToFill()
                            .frame(width: proxy.size.width, height: proxy.size.height).clipped()
                    }
                } else {
                    Image(systemName: "video.doorbell.fill").font(.system(size: 40))
                        .foregroundStyle(.white.opacity(0.6))
                }
            }
            .overlay(alignment: .bottomTrailing) {
                Image(systemName: "play.fill").font(.callout.weight(.bold))
                    .frame(width: 40, height: 40)
                    .foregroundStyle(.white).background(.black.opacity(0.6), in: Circle()).padding(10)
            }
            .overlay(alignment: .topLeading) {
                CameraStatusOverlay(status: library.status(for: camera)).padding(10)
            }
            .overlay(alignment: .bottomLeading) {
                if let picture { PictureAge(picture: picture).padding(10) }
            }
            .clipShape(RoundedRectangle(cornerRadius: 16, style: .continuous))
    }
}
/// Where the preview came from and how old it is, so an old picture never
/// passes for the view at the door.
private struct PictureAge: View {
    let picture: CameraPicture

    var body: some View {
        TimelineView(.everyMinute) { _ in
            Label(Self.source(picture) + " · " + (picture.taken.map { CameraStatusOverlay.age(of: $0) } ?? "time unknown"),
                  systemImage: Self.symbol(picture.source))
        }
        .font(.caption.weight(.semibold))
        .foregroundStyle(.white)
        .padding(.horizontal, 9)
        .padding(.vertical, 6)
        .background(.black.opacity(0.82), in: RoundedRectangle(cornerRadius: 9))
    }

    private static func symbol(_ source: CameraPicture.Source) -> String {
        switch source {
        case .snapshot: "camera"
        case .motionClip, .dingClip: "film"
        case .liveView: "video"
        }
    }

    private static func source(_ picture: CameraPicture) -> String {
        switch picture.source {
        case .snapshot: "Snapshot"
        case .motionClip: "Motion clip"
        case .dingClip: "Doorbell clip"
        case .liveView: "Live view"
        }
    }

    static func spoken(_ picture: CameraPicture?) -> String {
        guard let picture else { return "" }
        let when = picture.taken.map { CameraStatusOverlay.age(of: $0, unitsStyle: .wide) } ?? "at an unknown time"
        return "picture from " + source(picture).lowercased() + ", " + when
    }
}
