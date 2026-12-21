import UIKit

/// The newest picture the server can give for a camera, and when it was taken.
struct CameraPicture {
    enum Source { case snapshot, motionClip, dingClip, liveView }

    let image: UIImage
    /// nil when the server does not say. Ring Off sends no time with its snapshots.
    let taken: Date?
    let source: Source
    /// The recording the frame came from, so deleting it removes the picture.
    var clipID: String? = nil
}

struct DeletionProgress: Equatable {
    let done: Int
    let total: Int
}

@MainActor
final class CameraLibrary: ObservableObject, Identifiable {
    let id = UUID()
    let api: RingAPI
    let saver = ClipSaver()
    @Published private(set) var cameras = [RingCamera]()
    @Published private(set) var recordings = [RingRecording]()
    @Published private(set) var cameraError: String?
    @Published private(set) var recordingError: String?
    @Published private(set) var deletionError: String?
    /// Set while several clips are being deleted.
    @Published private(set) var deletionProgress: DeletionProgress?
    /// Days Ring Off keeps clips; nil until its settings have been read.
    @Published private(set) var retentionDays: Int?
    @Published private(set) var loadedCameras = false
    @Published private(set) var loadedRecordings = false
    @Published private(set) var expired = false
    @Published private(set) var snapshotRevision = 0
    @Published private var cameraStatuses: [String: CameraStatus] = [:]
    @Published private var pictures: [String: CameraPicture] = [:]
    private var statusRequest: Task<Void, Never>?
    private var lastStatusAttempt: ContinuousClock.Instant?
    private var pictureRequest: Task<Void, Never>?
    private var lastPictureAttempt: ContinuousClock.Instant?
    private var picturedCameras = [RingCamera]()
    private var clipFrames: [String: CGImage] = [:]
    private var unusableClips = Set<String>()
    private var deleting = Set<String>()
    private var monitoringPictures = false
    private var cameraGeneration = 0
    private var recordingGeneration = 0

    init(api: RingAPI) { self.api = api }

    func refreshCameras() async {
        async let statuses: Void = refreshStatuses()
        await refreshCameraList()
        await refreshPictures()
        await statuses
    }

    func refreshCameraList() async {
        cameraGeneration += 1
        let generation = cameraGeneration
        do {
            let result = try await api.cameras()
            guard !Task.isCancelled, generation == cameraGeneration else { return }
            cameras = result
            cameraError = nil
            snapshotRevision += 1
        } catch {
            guard !Task.isCancelled, generation == cameraGeneration else { return }
            cameraError = message(for: error)
        }
        loadedCameras = true
    }

    func status(for camera: RingCamera) -> CameraStatus? {
        guard let id = camera.deviceID, !id.isEmpty else { return nil }
        return cameraStatuses[id.lowercased()]
    }

    /// The preview list and live player hand off the same polling schedule.
    /// Pull-to-refresh can also join a request already in flight.
    func monitorCameraStatuses() async {
        let clock = ContinuousClock()
        while !Task.isCancelled {
            if let lastStatusAttempt {
                do { try await clock.sleep(until: lastStatusAttempt.advanced(by: .seconds(30))) }
                catch { return }
                // A manual refresh may have moved the next poll while we slept.
                if lastStatusAttempt != self.lastStatusAttempt { continue }
            }
            guard !Task.isCancelled else { return }
            await refreshStatuses()
        }
    }

    func pauseCameraStatuses() {
        statusRequest?.cancel()
        statusRequest = nil
        lastStatusAttempt = nil
    }

    private func refreshStatuses() async {
        if let statusRequest { await statusRequest.value; return }
        lastStatusAttempt = .now
        let request = Task { [weak self, api] in
            let readings = try? await api.cameraStatuses()
            guard let self, !Task.isCancelled else { return }
            // Keep the last readings through a network failure. The overlay
            // shows when the camera reported them.
            if let readings, readings != cameraStatuses { cameraStatuses = readings }
            statusRequest = nil
        }
        statusRequest = request
        await request.value
    }

    func picture(for camera: RingCamera) -> CameraPicture? {
        pictures[camera.id]
    }

    /// Ring Off can't announce a new picture, so look again every minute while
    /// the previews are on screen. Neither source wakes the doorbell.
    func monitorPictures() async {
        monitoringPictures = true
        defer { monitoringPictures = false }
        let clock = ContinuousClock()
        while !Task.isCancelled {
            if let lastPictureAttempt, picturedCameras == cameras {
                do { try await clock.sleep(until: lastPictureAttempt.advanced(by: .seconds(60))) }
                catch { return }
                if lastPictureAttempt != self.lastPictureAttempt { continue }
            }
            guard !Task.isCancelled else { return }
            await refreshPictures()
        }
    }

    func pausePictures() {
        pictureRequest?.cancel()
        pictureRequest = nil
        lastPictureAttempt = nil
    }

    func refreshPictures() async {
        if let pictureRequest, picturedCameras == cameras { await pictureRequest.value; return }
        guard !Task.isCancelled else { return }
        // A changed camera list supersedes a request already in flight.
        pictureRequest?.cancel()
        lastPictureAttempt = .now
        let wanted = cameras
        picturedCameras = wanted
        let request = Task { [weak self] in
            guard let self else { return }
            if !wanted.isEmpty { await refreshRecordings() }
            var found: [String: [CameraPicture]] = [:]
            var frames: [String: CGImage] = [:]
            for camera in wanted {
                guard !Task.isCancelled else { return }
                var choices = [CameraPicture]()
                var unreachable = false
                do {
                    if let snapshot = try await api.snapshot(for: camera), let image = UIImage(data: snapshot.data) {
                        choices.append(CameraPicture(image: image, taken: snapshot.taken, source: .snapshot))
                    }
                } catch { unreachable = true }
                if case let (clip, frame)? = await newestFrame(for: camera, keeping: &frames) {
                    choices.append(CameraPicture(image: UIImage(cgImage: frame), taken: clip.created,
                                                 source: clip.kind == "ding" ? .dingClip : .motionClip, clipID: clip.id))
                }
                // Keep the old picture when the server can't be reached.
                if !choices.isEmpty || !unreachable { found[camera.id] = choices }
            }
            guard !Task.isCancelled else { return }
            // A clip deleted while this ran must not come back as a preview.
            let listed = Set(recordings.map(\.id))
            clipFrames = frames.filter { listed.contains($0.key) }
            for (id, choices) in found {
                let live = pictures[id].flatMap { $0.source == .liveView ? $0 : nil }
                let current = choices.filter { $0.clipID.map(listed.contains) ?? true }
                pictures[id] = Self.newest(current + [live].compactMap { $0 })
            }
            pictureRequest = nil
        }
        pictureRequest = request
        await request.value
    }

    /// A picture whose time is known wins over one whose time isn't.
    private static func newest(_ choices: [CameraPicture]) -> CameraPicture? {
        choices.max { ($0.taken ?? .distantPast) < ($1.taken ?? .distantPast) }
    }

    /// The live view's frames are the freshest pictures there are, and the
    /// camera is already awake for them. Publishes at most every 10 seconds.
    func rememberLiveFrame(_ frame: CGImage, for camera: RingCamera) {
        if let shown = pictures[camera.id], shown.source == .liveView,
           let taken = shown.taken, taken.timeIntervalSinceNow > -10 { return }
        pictures[camera.id] = CameraPicture(image: UIImage(cgImage: frame), taken: .now, source: .liveView)
    }

    /// The motion and ding clips are the freshest pictures a battery doorbell
    /// gives without a Ring subscription. The newest clip may still be recording.
    private func newestFrame(for camera: RingCamera, keeping frames: inout [String: CGImage]) async -> (RingRecording, CGImage)? {
        guard let id = camera.deviceID?.lowercased(), !id.isEmpty else { return nil }
        let clips = recordings.filter { $0.deviceID.lowercased() == id && !unusableClips.contains($0.id) }
        for clip in clips.prefix(2) {
            if let frame = clipFrames[clip.id] ?? frames[clip.id] {
                frames[clip.id] = frame
                return (clip, frame)
            }
            do {
                let frame = try await api.lastFrame(of: clip)
                frames[clip.id] = frame
                return (clip, frame)
            } catch {
                if Task.isCancelled { return nil }
                // A clip finished minutes ago that still won't decode never will.
                // A network failure says nothing about the clip.
                let failure = error as NSError
                let offline = failure.domain == NSURLErrorDomain ||
                    (failure.userInfo[NSUnderlyingErrorKey] as? NSError)?.domain == NSURLErrorDomain
                if !offline, clip.created < .now.addingTimeInterval(-180) { unusableClips.insert(clip.id) }
            }
        }
        return nil
    }

    func refreshRecordings() async {
        recordingGeneration += 1
        let generation = recordingGeneration
        do {
            let result = try await api.recordings()
            guard !Task.isCancelled, generation == recordingGeneration else { return }
            recordings = result.filter { !deleting.contains($0.id) }
            recordingError = nil
        } catch {
            guard !Task.isCancelled, generation == recordingGeneration else { return }
            recordingError = message(for: error)
        }
        loadedRecordings = true
    }

    /// Keeps the last value when the settings can't be read.
    func refreshRecordingSettings() async {
        guard let settings = try? await api.recordingSettings() else { return }
        retentionDays = settings.retentionDays
    }

    /// Clips leave the list at once and come back if Ring Off refuses. Ring Off
    /// has no bulk delete, so a few requests run at a time.
    func delete(_ clips: [RingRecording]) {
        let clips = clips.filter { !deleting.contains($0.id) }
        guard !clips.isEmpty else { return }
        let ids = Set(clips.map(\.id))
        deleting.formUnion(ids)
        deletionError = nil
        recordings.removeAll { ids.contains($0.id) }
        clipFrames = clipFrames.filter { !ids.contains($0.key) }
        unusableClips.subtract(ids)
        var droppedPicture = false
        for (cameraID, picture) in pictures where picture.clipID.map(ids.contains) == true {
            pictures[cameraID] = nil
            lastPictureAttempt = nil // The previews look for the next picture when shown.
            droppedPicture = true
        }
        let counted = clips.count > 1
        if counted {
            let progress = deletionProgress ?? DeletionProgress(done: 0, total: 0)
            deletionProgress = DeletionProgress(done: progress.done, total: progress.total + clips.count)
        }
        // Finish even if the app goes to the background part way through.
        let background = UIApplication.shared.beginBackgroundTask(withName: "Delete clips")
        Task { [api] in
            var failures = [(RingRecording, Error)]()
            await withTaskGroup(of: (RingRecording, Error?).self) { group in
                var waiting = clips.makeIterator()
                func next() -> Bool {
                    guard let clip = waiting.next() else { return false }
                    group.addTask {
                        do { try await api.deleteRecording(clip); return (clip, nil) }
                        catch { return (clip, error) }
                    }
                    return true
                }
                for _ in 0..<4 {
                    if !next() { break }
                }
                for await (clip, error) in group {
                    if let error { failures.append((clip, error)) }
                    if counted, let progress = deletionProgress {
                        deletionProgress = DeletionProgress(done: progress.done + 1, total: progress.total)
                    }
                    _ = next()
                }
            }
            deleting.subtract(ids)
            if let progress = deletionProgress, progress.done >= progress.total { deletionProgress = nil }
            // A list read while the delete ran may still contain the clips.
            recordingGeneration += 1
            UIApplication.shared.endBackgroundTask(background)
            // A preview on screen shows the next picture now rather than at the next poll.
            if droppedPicture && monitoringPictures { Task { await refreshPictures() } }
            guard let (first, error) = failures.first else { return }
            let restored = failures.map(\.0).filter { clip in !recordings.contains { $0.id == clip.id } }
            recordings = (recordings + restored).sorted { $0.created > $1.created }
            let reason = message(for: error)
            if clips.count == 1 {
                deletionError = "Couldn’t delete the clip from \(first.created.formatted(date: .omitted, time: .shortened)). " + reason
            } else {
                deletionError = "\(failures.count) of \(clips.count) clips couldn’t be deleted. " + reason
            }
        }
    }

    /// Lets other screens report a failed request the way the library does,
    /// including sending an expired session to sign-in.
    func describe(_ error: Error) -> String {
        message(for: error)
    }

    /// Pull to refresh on the home screen: cameras, previews, readings and events.
    func refreshAll() async {
        deletionError = nil
        async let settings: Void = refreshRecordingSettings()
        async let cameras: Void = refreshCameras()
        await refreshRecordings()
        await cameras
        await settings
    }

    func name(for deviceID: String) -> String {
        cameras.first { $0.deviceID == deviceID || $0.id == deviceID }?.name ?? deviceID
    }

    private func message(for error: Error) -> String {
        if case RingAPIError.unauthorized = error { expired = true }
        return error.localizedDescription
    }
}
