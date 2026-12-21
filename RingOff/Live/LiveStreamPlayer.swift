import AVFoundation
import CoreMedia
import os
import VideoToolbox

private let log = Logger(subsystem: Bundle.main.bundleIdentifier ?? "RingOff", category: "live")

/// Plays Ring Off's go2rtc stream: fragmented MP4 over the webapp's signed-in
/// /ws/video socket. Video is decoded here with VideoToolbox, so a picture that
/// stops changing is noticed, and shown on a display layer; AAC audio goes to a
/// sample-buffer audio renderer. Any failure other than sign-in ends `run` with
/// `LiveStreamPlayer.Fallback` so the caller can switch to MJPEG.
final class LiveStreamPlayer: @unchecked Sendable {
    enum Event { case playing, frame(CGImage), sound(Bool) }

    struct Fallback: Error, CustomStringConvertible {
        let description: String
    }

    let displayLayer = AVSampleBufferDisplayLayer()
    private let queue = DispatchQueue(label: "ringoff.live-player", qos: .userInitiated)
    private let audioRenderer = AVSampleBufferAudioRenderer()
    private let synchronizer = AVSampleBufferRenderSynchronizer()

    // Everything below is used only on `queue`.
    private var events: (@MainActor (Event) -> Void)?
    private var demuxer = FMP4Demuxer()
    private var initialized = false
    private var failure: Fallback?
    private var stopped = false
    private var muted = false
    private var callActive = false
    private var sessionActive = false
    private var decoder: VTDecompressionSession?
    private var videoFormat: CMVideoFormatDescription?
    private var parameterSets: [Data] = []
    private var waitingForKeyframe = true
    private var audioFormat: CMAudioFormatDescription?
    private var pendingMessages = 0
    // Timing: media time `anchorMedia` is shown at host time `anchorHost`.
    private var anchorMedia: Double?
    private var anchorHost = 0.0
    private var windowStart = 0.0
    private var windowMaxSlack = -Double.infinity
    private var lastShownMedia = -Double.infinity
    private var lastPreview = 0.0
    private var lastSlack = 0.0
    // Counters for the periodic log line.
    private var framesShown = 0
    private var decodeFailures = 0
    private var audioEnqueued = 0
    private var lastReport = 0.0
    // Watchdog marks, in host seconds.
    private var startedAt = 0.0
    private var firstKeyframeAt: Double?
    private var lastDataAt: Double?
    private var lastShownAt: Double?

    /// How long the earliest-arriving frame of the last few seconds waits before
    /// it is shown; frames that arrive later than that are shown at once.
    private static let buffer = 0.15

    init() {
        displayLayer.videoGravity = .resizeAspect
        // Like the MJPEG view, live video does not keep the screen awake.
        displayLayer.preventsDisplaySleepDuringVideoPlayback = false
        synchronizer.addRenderer(audioRenderer)
    }

    func setMuted(_ value: Bool) {
        queue.async { [self] in
            muted = value
            audioRenderer.isMuted = muted || callActive
            log.info("Live sound muted: \(self.audioRenderer.isMuted)")
            activateSessionIfNeeded()
        }
    }

    /// A Talk call owns the audio session while it runs. When it ends the
    /// intercom deactivates the session, so take it back and resume the sound.
    func setCallActive(_ value: Bool) {
        queue.async { [self] in
            let ended = callActive && !value
            callActive = value
            audioRenderer.isMuted = muted || callActive
            if ended || value { log.info("Live sound muted: \(self.audioRenderer.isMuted) (Talk \(value ? "active" : "ended"))") }
            if value { sessionActive = false }
            if ended {
                activateSessionIfNeeded()
                restartAudioClock()
            }
        }
    }

    func run(request: URLRequest, events: @escaping @MainActor (Event) -> Void) async throws {
        let session = URLSession(configuration: .ephemeral)
        let socket = session.webSocketTask(with: request)
        socket.maximumMessageSize = 8 << 20
        queue.sync {
            self.events = events
            startedAt = Self.hostNow()
        }
        let interruptions = NotificationCenter.default.addObserver(
            forName: AVAudioSession.interruptionNotification, object: nil, queue: nil
        ) { [weak self] note in
            let type = note.userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt
            guard type == AVAudioSession.InterruptionType.ended.rawValue, let self else { return }
            self.queue.async {
                self.sessionActive = false
                self.activateSessionIfNeeded()
                self.restartAudioClock()
            }
        }
        defer {
            NotificationCenter.default.removeObserver(interruptions)
            socket.cancel(with: .goingAway, reason: nil)
            session.invalidateAndCancel()
            queue.sync { teardown() }
        }
        socket.resume()
        try await withTaskCancellationHandler {
            try await withThrowingTaskGroup(of: Void.self) { group in
                group.addTask { try await self.receive(from: socket) }
                group.addTask { try await self.watch() }
                // A pending receive ignores task cancellation; closing the socket ends it.
                defer {
                    socket.cancel(with: .goingAway, reason: nil)
                    group.cancelAll()
                }
                try await group.next()
            }
        } onCancel: {
            // Closing the view must release the doorbell at once.
            socket.cancel(with: .goingAway, reason: nil)
        }
    }

    // MARK: Socket

    private func receive(from socket: URLSessionWebSocketTask) async throws {
        do {
            // go2rtc picks the tracks it can send in these formats.
            try await socket.send(.string(#"{"type":"mse","value":"avc1.640029,avc1.64002A,avc1.640033,mp4a.40.2"}"#))
            while !Task.isCancelled {
                switch try await socket.receive() {
                case .string(let text): try readControl(text)
                case .data(let data):
                    queue.sync { pendingMessages += 1 }
                    queue.async { [self] in
                        pendingMessages -= 1
                        consume(data)
                    }
                @unknown default: throw Fallback(description: "unknown socket message")
                }
            }
        } catch let fallback as Fallback {
            throw fallback
        } catch {
            if Task.isCancelled { throw CancellationError() }
            switch (socket.response as? HTTPURLResponse)?.statusCode {
            case 401, 403: throw LiveStreamError.signInRequired
            case let status? where status != 101: throw Fallback(description: "socket refused (HTTP \(status))")
            default: throw Fallback(description: "socket closed: \(error.localizedDescription)")
            }
        }
    }

    private func readControl(_ text: String) throws {
        struct Control: Decodable { let type: String; let value: String? }
        guard let control = try? JSONDecoder().decode(Control.self, from: Data(text.utf8)) else {
            throw Fallback(description: "unreadable control message")
        }
        switch control.type {
        case "mse": return
        case "error": throw Fallback(description: "server: " + (control.value ?? "error"))
        default: return
        }
    }

    // MARK: Watchdog

    private struct Marks {
        var failure: Fallback?
        var startedAt: Double
        var firstKeyframeAt: Double?
        var lastDataAt: Double?
        var lastShownAt: Double?
    }

    private func watch() async throws {
        while !Task.isCancelled {
            try await Task.sleep(for: .milliseconds(250))
            let marks = queue.sync {
                Marks(failure: failure, startedAt: startedAt, firstKeyframeAt: firstKeyframeAt,
                      lastDataAt: lastDataAt, lastShownAt: lastShownAt)
            }
            if let failure = marks.failure { throw failure }
            let now = Self.hostNow()
            // A sleeping doorbell normally sends its first picture within a few
            // seconds. Past that, hand over to the MJPEG feed, which waits out a
            // slow wake as it always has, so a broken stream path costs seconds
            // rather than a minute.
            if marks.firstKeyframeAt == nil, now - marks.startedAt > 15 {
                throw Fallback(description: "no picture after 15 s")
            }
            if let keyframe = marks.firstKeyframeAt, marks.lastShownAt == nil, now - keyframe > 8 {
                throw Fallback(description: "no frame decoded 8 s after the first keyframe")
            }
            if let shown = marks.lastShownAt, let data = marks.lastDataAt, now - shown > 5, now - data < 2 {
                throw Fallback(description: "picture frozen while the stream is arriving")
            }
            if let data = marks.lastDataAt, now - data > 15 {
                throw Fallback(description: "stream stopped arriving")
            }
        }
        throw CancellationError()
    }

    // MARK: Media (queue)

    private func consume(_ data: Data) {
        guard !stopped, failure == nil else { return }
        lastDataAt = Self.hostNow()
        do {
            guard initialized else {
                try demuxer.readInit(data)
                initialized = true
                parameterSets = demuxer.videoTrack?.parameterSets ?? []
                setUpAudio()
                return
            }
            for sample in try demuxer.samples(in: data) {
                switch sample.kind {
                case .video: decode(sample)
                case .audio: enqueueAudio(sample)
                }
            }
        } catch {
            failure = Fallback(description: "unreadable stream: \(error)")
        }
    }

    private func decode(_ sample: FMP4Demuxer.Sample) {
        if sample.isKeyframe {
            if firstKeyframeAt == nil { firstKeyframeAt = Self.hostNow() }
            let sets = FMP4Demuxer.parameterSets(inKeyframe: sample.data)
            if !sets.isEmpty, sets != parameterSets {
                parameterSets = sets
                invalidateDecoder()
            }
            if decoder == nil { makeDecoder() }
            waitingForKeyframe = false
        }
        // After a damaged frame, the frames that depend on it would only fail too.
        // The decode queue falling far behind is handled the same way.
        if pendingMessages > 120 { waitingForKeyframe = true }
        guard !waitingForKeyframe, let decoder, let videoFormat,
              let buffer = Self.sampleBuffer(sample, format: videoFormat) else { return }
        var image: CVImageBuffer?
        // Without the asynchronous flag the handler runs before this call returns.
        let status = VTDecompressionSessionDecodeFrame(decoder, sampleBuffer: buffer, flags: [],
                                                       infoFlagsOut: nil) { status, _, decoded, _, _ in
            if status == noErr { image = decoded }
        }
        VTDecompressionSessionWaitForAsynchronousFrames(decoder)
        guard status == noErr, let image else {
            decodeFailures += 1
            waitingForKeyframe = true
            if status == kVTInvalidSessionErr { invalidateDecoder() }
            return
        }
        present(image, at: sample.time.seconds)
    }

    private func makeDecoder() {
        guard let format = Self.videoFormat(parameterSets) else { return }
        let attributes = [kCVPixelBufferPixelFormatTypeKey: kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange,
                          kCVPixelBufferIOSurfacePropertiesKey: [String: Any]()] as [CFString: Any]
        var session: VTDecompressionSession?
        let status = VTDecompressionSessionCreate(allocator: nil, formatDescription: format, decoderSpecification: nil,
                                                  imageBufferAttributes: attributes as CFDictionary,
                                                  outputCallback: nil, decompressionSessionOut: &session)
        guard status == noErr, let session else {
            failure = Fallback(description: "video decoder unavailable (\(status))")
            return
        }
        decoder = session
        videoFormat = format
    }

    private func invalidateDecoder() {
        if let decoder { VTDecompressionSessionInvalidate(decoder) }
        decoder = nil
        videoFormat = nil
    }

    /// Frames are shown on the host clock: the earliest-arriving frame of the
    /// last few seconds waits `buffer`, so ordinary jitter does not stutter,
    /// and a frame that arrives later than that is shown at once. Every three
    /// seconds the plan is corrected toward that target, so delay cannot build
    /// up; a frame that would wait more than a second jumps straight back to live.
    private func present(_ image: CVImageBuffer, at media: Double) {
        let now = Self.hostNow()
        if anchorMedia == nil || media < lastShownMedia - 1 {
            // First frame, or the stream's clock started over.
            lastShownMedia = -.infinity
            reanchor(media: media, host: now + Self.buffer)
        }
        var slack = anchorHost + (media - (anchorMedia ?? media)) - now
        if slack > 1 {
            log.info("Live: \(slack, format: .fixed(precision: 2)) s behind, back to live")
            reanchor(media: media, host: now + Self.buffer)
            slack = Self.buffer
        }
        lastSlack = slack
        windowMaxSlack = max(windowMaxSlack, slack)
        if now - windowStart > 3 {
            let correction = Self.buffer - windowMaxSlack
            if abs(correction) > 0.1 {
                log.info("Live: timing corrected by \(correction, format: .fixed(precision: 2)) s")
                anchorHost += correction
                restartAudioClock()
            }
            windowStart = now
            windowMaxSlack = -.infinity
        }
        if slack <= 0.005 {
            show(image, media: media)
        } else {
            queue.asyncAfter(deadline: .now() + slack) { [self] in show(image, media: media) }
        }
    }

    private func show(_ image: CVImageBuffer, media: Double) {
        guard !stopped, media > lastShownMedia, let buffer = Self.displayBuffer(image, media: media) else { return }
        lastShownMedia = media
        let renderer = displayLayer.sampleBufferRenderer
        if renderer.status == .failed { renderer.flush() }
        renderer.enqueue(buffer)
        let now = Self.hostNow()
        framesShown += 1
        if lastShownAt == nil {
            log.info("First frame after \(now - self.startedAt, format: .fixed(precision: 2)) s")
            emit(.playing)
        }
        lastShownAt = now
        if now - lastReport > 5 {
            lastReport = now
            log.info("Live: \(self.framesShown) frames shown, \(self.decodeFailures) not decodable, \(self.audioEnqueued) audio packets, audio \(self.audioRenderer.status.rawValue) muted \(self.audioRenderer.isMuted), clock \(self.synchronizer.rate), wait \(self.lastSlack, format: .fixed(precision: 2)) s")
        }
        // The camera list keeps the picture of the last live view.
        if now - lastPreview > 3 {
            lastPreview = now
            var picture: CGImage?
            VTCreateCGImageFromCVPixelBuffer(image, options: nil, imageOut: &picture)
            if let picture { emit(.frame(picture)) }
        }
    }

    private func reanchor(media: Double, host: Double) {
        anchorMedia = media
        anchorHost = host
        windowStart = Self.hostNow()
        windowMaxSlack = -.infinity
        restartAudioClock()
    }

    // MARK: Audio (queue)

    private func setUpAudio() {
        guard let track = demuxer.audioTrack, let config = track.audioConfig,
              let format = Self.audioFormat(config: config, cookie: track.audioDescriptor ?? config) else {
            emit(.sound(false))
            return
        }
        audioFormat = format
        log.info("Live sound: AAC \(config.map { String(format: "%02x", $0) }.joined(), privacy: .public)")
        audioRenderer.isMuted = muted || callActive
        activateSessionIfNeeded()
        emit(.sound(true))
    }

    private func enqueueAudio(_ sample: FMP4Demuxer.Sample) {
        guard let audioFormat, anchorMedia != nil else { return }
        if audioRenderer.status == .failed { audioRenderer.flush() }
        // Audio that is already due would only play out of step with the picture.
        guard sample.time.seconds >= synchronizer.currentTime().seconds - 0.05,
              let buffer = Self.audioBuffer(sample, format: audioFormat) else { return }
        audioRenderer.enqueue(buffer)
        audioEnqueued += 1
    }

    private func restartAudioClock() {
        guard let anchorMedia, audioFormat != nil else { return }
        audioRenderer.flush()
        synchronizer.setRate(1, time: CMTime(seconds: anchorMedia, preferredTimescale: 90_000),
                             atHostTime: CMTime(seconds: anchorHost, preferredTimescale: 1_000_000_000))
    }

    /// .playback plays the visitor even with the ring switch on silent. Activation
    /// blocks, and must be ordered after a Talk call's own session changes.
    private func activateSessionIfNeeded() {
        guard audioFormat != nil, !muted, !callActive, !sessionActive, !stopped else { return }
        sessionActive = true
        IntercomAudio.performSessionWork {
            let session = AVAudioSession.sharedInstance()
            do {
                try session.setCategory(.playback, mode: .default)
                try session.setActive(true)
                log.info("Live sound session active")
            } catch {
                log.error("Live audio session: \(String(describing: error), privacy: .public)")
            }
        }
    }

    private func teardown() {
        stopped = true
        events = nil
        invalidateDecoder()
        synchronizer.setRate(0, time: .zero)
        audioRenderer.flush()
        displayLayer.sampleBufferRenderer.flush()
        if sessionActive && !callActive {
            sessionActive = false
            IntercomAudio.performSessionWork {
                try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
            }
        }
    }

    private func emit(_ event: Event) {
        guard let events else { return }
        Task { @MainActor in events(event) }
    }

    // MARK: Sample buffers

    private static func hostNow() -> Double {
        CMClockGetTime(CMClockGetHostTimeClock()).seconds
    }

    private static func videoFormat(_ sets: [Data]) -> CMVideoFormatDescription? {
        guard sets.count >= 2 else { return nil }
        var format: CMVideoFormatDescription?
        let pointers = sets.map { set -> UnsafeMutablePointer<UInt8> in
            let pointer = UnsafeMutablePointer<UInt8>.allocate(capacity: set.count)
            set.copyBytes(to: pointer, count: set.count)
            return pointer
        }
        defer { pointers.forEach { $0.deallocate() } }
        let status = pointers.map { UnsafePointer($0) }.withUnsafeBufferPointer { pointerList in
            sets.map(\.count).withUnsafeBufferPointer { sizes in
                CMVideoFormatDescriptionCreateFromH264ParameterSets(
                    allocator: nil, parameterSetCount: sets.count, parameterSetPointers: pointerList.baseAddress!,
                    parameterSetSizes: sizes.baseAddress!, nalUnitHeaderLength: 4, formatDescriptionOut: &format)
            }
        }
        return status == noErr ? format : nil
    }

    private static func blockBuffer(_ data: Data) -> CMBlockBuffer? {
        var block: CMBlockBuffer?
        guard CMBlockBufferCreateWithMemoryBlock(allocator: nil, memoryBlock: nil, blockLength: data.count,
                                                 blockAllocator: nil, customBlockSource: nil, offsetToData: 0,
                                                 dataLength: data.count, flags: kCMBlockBufferAssureMemoryNowFlag,
                                                 blockBufferOut: &block) == noErr, let block else { return nil }
        let copied = data.withUnsafeBytes { bytes in
            CMBlockBufferReplaceDataBytes(with: bytes.baseAddress!, blockBuffer: block, offsetIntoDestination: 0,
                                          dataLength: data.count)
        }
        return copied == noErr ? block : nil
    }

    private static func sampleBuffer(_ sample: FMP4Demuxer.Sample, format: CMVideoFormatDescription) -> CMSampleBuffer? {
        guard let block = blockBuffer(sample.data) else { return nil }
        var timing = CMSampleTimingInfo(duration: sample.duration, presentationTimeStamp: sample.time,
                                        decodeTimeStamp: .invalid)
        var size = sample.data.count
        var buffer: CMSampleBuffer?
        CMSampleBufferCreateReady(allocator: nil, dataBuffer: block, formatDescription: format, sampleCount: 1,
                                  sampleTimingEntryCount: 1, sampleTimingArray: &timing, sampleSizeEntryCount: 1,
                                  sampleSizeArray: &size, sampleBufferOut: &buffer)
        return buffer
    }

    private static func displayBuffer(_ image: CVImageBuffer, media: Double) -> CMSampleBuffer? {
        var format: CMVideoFormatDescription?
        guard CMVideoFormatDescriptionCreateForImageBuffer(allocator: nil, imageBuffer: image,
                                                           formatDescriptionOut: &format) == noErr,
              let format else { return nil }
        var timing = CMSampleTimingInfo(duration: .invalid,
                                        presentationTimeStamp: CMTime(seconds: media, preferredTimescale: 90_000),
                                        decodeTimeStamp: .invalid)
        var buffer: CMSampleBuffer?
        guard CMSampleBufferCreateReadyWithImageBuffer(allocator: nil, imageBuffer: image, formatDescription: format,
                                                       sampleTiming: &timing, sampleBufferOut: &buffer) == noErr,
              let buffer else { return nil }
        // Timing is done here, so the layer shows each frame as it arrives.
        if let attachments = CMSampleBufferGetSampleAttachmentsArray(buffer, createIfNecessary: true),
           CFArrayGetCount(attachments) > 0 {
            let first = unsafeBitCast(CFArrayGetValueAtIndex(attachments, 0), to: CFMutableDictionary.self)
            CFDictionarySetValue(first, Unmanaged.passUnretained(kCMSampleAttachmentKey_DisplayImmediately).toOpaque(),
                                 Unmanaged.passUnretained(kCFBooleanTrue).toOpaque())
        }
        return buffer
    }

    private static func audioFormat(config: Data, cookie: Data) -> CMAudioFormatDescription? {
        // AudioSpecificConfig: 5 bits object type, 4 bits rate index, 4 bits channels.
        guard config.count >= 2 else { return nil }
        let bits = UInt16(config[config.startIndex]) << 8 | UInt16(config[config.startIndex + 1])
        let rates: [Double] = [96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350]
        let rateIndex = Int(bits >> 7 & 0xf), channels = UInt32(bits >> 3 & 0xf)
        guard rateIndex < rates.count, channels > 0 else { return nil }
        var description = AudioStreamBasicDescription(
            mSampleRate: rates[rateIndex], mFormatID: kAudioFormatMPEG4AAC, mFormatFlags: 0, mBytesPerPacket: 0,
            mFramesPerPacket: 1024, mBytesPerFrame: 0, mChannelsPerFrame: channels, mBitsPerChannel: 0, mReserved: 0)
        var format: CMAudioFormatDescription?
        let status = cookie.withUnsafeBytes { bytes in
            CMAudioFormatDescriptionCreate(allocator: nil, asbd: &description, layoutSize: 0, layout: nil,
                                           magicCookieSize: cookie.count, magicCookie: bytes.baseAddress,
                                           extensions: nil, formatDescriptionOut: &format)
        }
        return status == noErr ? format : nil
    }

    private static func audioBuffer(_ sample: FMP4Demuxer.Sample, format: CMAudioFormatDescription) -> CMSampleBuffer? {
        guard let block = blockBuffer(sample.data) else { return nil }
        var packet = AudioStreamPacketDescription(mStartOffset: 0, mVariableFramesInPacket: 0,
                                                  mDataByteSize: UInt32(sample.data.count))
        var buffer: CMSampleBuffer?
        CMAudioSampleBufferCreateReadyWithPacketDescriptions(
            allocator: nil, dataBuffer: block, formatDescription: format, sampleCount: 1,
            presentationTimeStamp: sample.time, packetDescriptions: &packet, sampleBufferOut: &buffer)
        return buffer
    }
}
