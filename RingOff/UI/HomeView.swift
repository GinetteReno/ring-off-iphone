import SwiftUI

/// One screen: the camera previews, then the recorded events in the same list.
struct HomeView: View {
    @ObservedObject var library: CameraLibrary
    @EnvironmentObject private var connection: ServerConnection
    @ObservedObject private var push = RingPush.shared
    @Environment(\.scenePhase) private var scenePhase
    @State private var presentation: Presentation?
    @State private var filter = EventFilter.all
    @State private var editMode = EditMode.inactive
    @State private var selection = Set<RingRecording.ID>()
    @State private var confirmingSelected = false
    @State private var confirmingAll = false

    private enum Presentation: Identifiable {
        case settings
        case live(RingCamera)
        case recording(RingRecording)

        var id: String {
            switch self {
            case .settings: "settings"
            case .live(let camera): "live/" + camera.id
            case .recording(let clip): "clip/" + clip.id
            }
        }
    }

    private var showingHome: Bool {
        scenePhase == .active && presentation == nil
    }

    /// The clips the filter shows, which is what Delete All removes.
    private var shownClips: [RingRecording] {
        library.recordings.filter(filter.includes)
    }

    var body: some View {
        // One spinner for the whole screen until either half has loaded.
        let loading = !library.loadedCameras && !library.loadedRecordings
        NavigationStack {
            List(selection: $selection) {
                CameraRows(library: library, showsLoading: !loading) { presentation = .live($0) }
                if !loading {
                    EventsView(library: library, saver: library.saver, filter: $filter,
                               selecting: editMode.isEditing, showsLoading: true) { presentation = .recording($0) }
                }
            }
            .listStyle(.plain)
            .environment(\.editMode, $editMode)
            .overlay { if loading { ProgressView("Loading…") } }
            .refreshable { await library.refreshAll() }
            .navigationTitle("Ring Off")
            .toolbar { toolbar }
            .modifier(ClipSaveStatus(saver: library.saver, active: presentation == nil))
        }
        .task(id: scenePhase) {
            guard scenePhase == .active else { return }
            await library.refreshCameraList()
            openPendingCamera()
        }
        // Events refresh when the screen appears and on returning to the foreground.
        .task(id: scenePhase == .active) {
            guard scenePhase == .active else { return }
            async let settings: Void = library.refreshRecordingSettings()
            await library.refreshRecordings()
            await settings
        }
        .task(id: showingHome) {
            if showingHome { await library.monitorCameraStatuses() }
        }
        // Restarts when the camera list changes so new cameras get a picture at once.
        .task(id: showingHome ? library.cameras : nil) {
            if showingHome { await library.monitorPictures() }
        }
        .onChange(of: scenePhase, initial: true) { _, phase in
            if phase == .active { Task { await push.refreshRegistration() } }
            else {
                library.pauseCameraStatuses()
                library.pausePictures()
            }
        }
        .onChange(of: filter) { _, _ in
            selection.formIntersection(shownClips.map(\.id))
        }
        .onChange(of: library.recordings) { _, recordings in
            selection.formIntersection(recordings.map(\.id))
            if recordings.isEmpty { setSelecting(false) }
        }
        .onChange(of: push.pendingRoute, initial: true) { _, _ in openPendingCamera() }
        .onChange(of: library.snapshotRevision) { _, _ in openPendingCamera() }
        .onChange(of: library.expired) { _, expired in
            if expired { connection.requireLogin(for: library.id) }
        }
        .fullScreenCover(item: $presentation) { item in
            switch item {
            case .settings: settingsSheet
            case .recording(let recording): RecordingView(recording: recording, library: library)
            case .live(let camera):
                LiveView(camera: camera, library: library)
                    .task(id: scenePhase) {
                        if scenePhase == .active { await library.monitorCameraStatuses() }
                        else { library.pauseCameraStatuses() }
                    }
            }
        }
    }

    @ToolbarContentBuilder private var toolbar: some ToolbarContent {
        ToolbarItem(placement: .topBarTrailing) {
            if editMode.isEditing {
                Button("Done") { setSelecting(false) }.fontWeight(.semibold)
            } else if !library.recordings.isEmpty {
                clipMenu
            }
        }
        ToolbarItem(placement: .topBarTrailing) {
            Button { presentation = .settings } label: { Image(systemName: "gearshape") }
                .accessibilityLabel("Settings")
        }
        if editMode.isEditing {
            ToolbarItem(placement: .bottomBar) {
                Button(role: .destructive) { confirmingSelected = true } label: {
                    Text(selection.isEmpty ? "Delete" : "Delete " + EventsView.count(selection.count, "Clip"))
                }
                .tint(.red)
                .disabled(selection.isEmpty)
                .confirmationDialog("Delete " + EventsView.count(selection.count, "clip") + "?",
                                    isPresented: $confirmingSelected, titleVisibility: .visible) {
                    Button("Delete " + EventsView.count(selection.count, "Clip"), role: .destructive) {
                        library.delete(library.recordings.filter { selection.contains($0.id) })
                        setSelecting(false)
                    }
                } message: {
                    Text("They are removed from your Ring Off server. This can’t be undone.")
                }
            }
        }
    }

    /// Select and Delete All, out of the way of the rows.
    private var clipMenu: some View {
        let shown = shownClips
        return Menu {
            Button { setSelecting(true) } label: { Label("Select Clips", systemImage: "checkmark.circle") }
                .disabled(shown.isEmpty)
            Button(role: .destructive) { confirmingAll = true } label: {
                Label(filter == .all ? "Delete All Clips…" : "Delete All \(filter.rawValue) Clips…", systemImage: "trash")
            }
            .disabled(shown.isEmpty || library.deletionProgress != nil)
        } label: {
            Image(systemName: "ellipsis.circle")
        }
        .accessibilityLabel("Clip actions")
        .confirmationDialog(deleteAllTitle(shown.count), isPresented: $confirmingAll, titleVisibility: .visible) {
            Button("Delete " + EventsView.count(shown.count, "Clip"), role: .destructive) {
                library.delete(shown)
            }
        } message: {
            Text("They are removed from your Ring Off server. This can’t be undone.")
        }
    }

    private func deleteAllTitle(_ count: Int) -> String {
        switch filter {
        case .all: count == 1 ? "Delete 1 clip?" : "Delete all \(count) clips?"
        case .ding: "Delete " + EventsView.count(count, "doorbell clip") + "?"
        case .motion: "Delete " + EventsView.count(count, "motion clip") + "?"
        }
    }

    private func setSelecting(_ selecting: Bool) {
        withAnimation {
            selection.removeAll()
            editMode = selecting ? .active : .inactive
        }
    }

    private var settingsSheet: some View {
        NavigationStack {
            Form {
                Section("Ring Off server") {
                    Text(connection.address).textSelection(.enabled)
                    Button("Change server") {
                        presentation = nil
                        connection.changeServer()
                    }
                }
                Section {
                    NavigationLink { RingPushSettingsView() } label: {
                        Label("Push notifications", systemImage: "bell")
                    }
                }
            }
            .navigationTitle("Settings")
            .toolbar {
                ToolbarItem(placement: .confirmationAction) { Button("Done") { presentation = nil } }
            }
        }
    }

    private func openPendingCamera() {
        guard let route = push.pendingRoute else { return }
        if let cameraID = route.cameraID {
            guard library.loadedCameras else { return }
            if let camera = library.cameras.first(where: { $0.deviceID == cameraID || $0.id == cameraID }) {
                presentation = .live(camera)
            } else {
                presentation = nil
                if library.cameraError != nil { return }
            }
        } else { presentation = nil }
        push.consume(route)
    }
}

struct LibraryPlaceholder: View {
    let title: String
    let icon: String
    let message: String
    var retry: (() async -> Void)? = nil

    var body: some View {
        ContentUnavailableView {
            Label(title, systemImage: icon)
        } description: {
            Text(message)
        } actions: {
            if let retry {
                Button("Try again") { Task { await retry() } }
                    .buttonStyle(.bordered)
            }
        }
    }
}
