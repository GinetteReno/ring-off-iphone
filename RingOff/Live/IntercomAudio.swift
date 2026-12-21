import AVFAudio
import Foundation

/// Activating a voice-chat session and initializing voice processing block the
/// calling thread. Every engine and session call runs on one serial queue, shared
/// by all calls, so a hang cannot freeze the live view and a finished call's
/// cleanup cannot deactivate the session of the next one.
final class IntercomAudio: @unchecked Sendable {
    typealias MicrophoneFrames = AsyncThrowingStream<Data, Error>
    private static let queue = DispatchQueue(label: "ringoff.intercom-audio", qos: .userInitiated)
    private let engine = AVAudioEngine()
    private let player = AVAudioPlayerNode()
    private let playbackFormat = AVAudioFormat(standardFormatWithSampleRate: IntercomWire.sampleRate, channels: 1)!
    // The properties below are only used on the queue.
    private var output: MicrophoneFrames.Continuation?
    private var configurationObserver: NSObjectProtocol?
    private var sessionActive = false
    private var tapInstalled = false
    private var stopped = false
    private var restarts = [ContinuousClock.Instant]()
    private var queuedFrames = 0

    /// The live player's audio session changes run on the same queue, so they
    /// come after a call's own activation and cleanup.
    static func performSessionWork(_ work: @escaping @Sendable () -> Void) {
        queue.async(execute: work)
    }

    func start() async throws -> MicrophoneFrames {
        try await withCheckedThrowingContinuation { result in
            Self.queue.async {
                do { result.resume(returning: try self.startEngine()) }
                catch { result.resume(throwing: error) }
            }
        }
    }

    private func startEngine() throws -> MicrophoneFrames {
        guard !stopped else { throw CancellationError() }
        let session = AVAudioSession.sharedInstance()
        // voiceChat enables HFP for Bluetooth headsets and keeps the microphone
        // and speaker on the same communication route.
        try session.setCategory(.playAndRecord, mode: .voiceChat, options: [.defaultToSpeaker])
        try? session.setPreferredIOBufferDuration(0.020)
        try session.setActive(true)
        sessionActive = true
        // The far-end voice must use this same engine for acoustic echo cancellation.
        try engine.inputNode.setVoiceProcessingEnabled(true)
        engine.attach(player)
        engine.connect(player, to: engine.mainMixerNode, format: playbackFormat)
        // A tap may hand us 80–200 ms in one callback even when we ask for 20.
        let (frames, continuation) = MicrophoneFrames.makeStream(bufferingPolicy: .bufferingNewest(12))
        output = continuation
        try installCapture()
        engine.prepare()
        try engine.start()
        player.play()
        // Voice processing reconfigures the I/O unit right after the first start,
        // and route changes do the same. Each time the engine stops itself and
        // leaves the tap on the old format. Without a restart both directions
        // go silent while the call still shows Talking.
        configurationObserver = NotificationCenter.default.addObserver(
            forName: .AVAudioEngineConfigurationChange, object: engine, queue: nil
        ) { [weak self] _ in
            Self.queue.async { self?.restartEngine() }
        }
        return frames
    }

    private func installCapture() throws {
        guard let continuation = output else { return }
        let input = engine.inputNode
        let format = input.outputFormat(forBus: 0)
        let capture = try IntercomCapture(input: format)
        let tapFrames = AVAudioFrameCount(max(1, (format.sampleRate * 0.020).rounded()))
        input.installTap(onBus: 0, bufferSize: tapFrames, format: nil) { @Sendable buffer, _ in
            do { try capture.convert(buffer) { continuation.yield($0) } }
            catch { continuation.finish(throwing: error) }
        }
        tapInstalled = true
    }

    private func restartEngine() {
        guard !stopped, sessionActive, !engine.isRunning else { return }
        // A long call may see several route changes. Only a burst means the
        // audio hardware will not settle.
        let now = ContinuousClock.now
        restarts = restarts.filter { $0.duration(to: now) < .seconds(10) } + [now]
        if tapInstalled {
            engine.inputNode.removeTap(onBus: 0)
            tapInstalled = false
        }
        queuedFrames = 0
        do {
            guard restarts.count <= 3 else { throw IntercomError.interrupted }
            try installCapture()
            engine.prepare()
            try engine.start()
            player.play()
        } catch {
            output?.finish(throwing: IntercomError.interrupted)
        }
    }

    func play(_ bytes: Data) throws {
        let buffer = try IntercomWire.playbackBuffer(bytes, format: playbackFormat)
        Self.queue.async { self.schedule(buffer) }
    }

    private func schedule(_ buffer: AVAudioPCMBuffer) {
        guard !stopped, engine.isRunning else { return }
        let count = Int(buffer.frameLength)
        // Cap queued playout at 180 ms even when packets arrive in a burst.
        guard queuedFrames + count <= 2880 else { return }
        queuedFrames += count
        player.scheduleBuffer(buffer, completionCallbackType: .dataPlayedBack) { [weak self] _ in
            Self.queue.async {
                guard let self else { return }
                self.queuedFrames = max(0, self.queuedFrames - count)
            }
        }
    }

    func stop() {
        Self.queue.async { self.stopEngine() }
    }

    private func stopEngine() {
        guard !stopped else { return }
        stopped = true
        if let configurationObserver { NotificationCenter.default.removeObserver(configurationObserver) }
        configurationObserver = nil
        output?.finish()
        output = nil
        if tapInstalled {
            engine.inputNode.removeTap(onBus: 0)
            tapInstalled = false
        }
        if player.isPlaying { player.stop() }
        engine.stop()
        queuedFrames = 0
        if sessionActive {
            try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
            sessionActive = false
        }
    }
}
