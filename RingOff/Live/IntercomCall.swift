import AVFAudio
import Foundation
import os
import SwiftUI

// Visible in Console.app with the iPhone connected, filtered by category "intercom".
private let log = Logger(subsystem: Bundle.main.bundleIdentifier ?? "RingOff", category: "intercom")

@MainActor
final class IntercomCall: ObservableObject {
    enum Phase: Equatable {
        case idle, permission, connecting, talking, denied, failed(String)

        var inCall: Bool {
            switch self {
            case .permission, .connecting, .talking: return true
            default: return false
            }
        }
    }

    @Published private(set) var phase = Phase.idle
    private var current: UUID?
    private var audio: IntercomAudio?
    private var socket: URLSessionWebSocketTask?
    private var receiveTask: Task<Void, Never>?
    private var sendTask: Task<Void, Never>?
    private var readyTimeout: Task<Void, Never>?

    func start(api: RingAPI, camera: RingCamera) {
        guard !phase.inCall else { return }
        let id = UUID()
        current = id
        phase = .permission
        receiveTask = Task {
            do {
                let request = try api.intercomRequest(for: camera)
                let allowed = await AVAudioApplication.requestRecordPermission()
                guard current == id else { return }
                guard allowed else { throw IntercomError.denied }
                let task = api.session.webSocketTask(with: request)
                task.maximumMessageSize = IntercomWire.maxPacketBytes
                socket = task
                phase = .connecting
                task.resume()
                readyTimeout = Task {
                    try? await Task.sleep(for: .seconds(90))
                    guard !Task.isCancelled, current == id, phase == .connecting else { return }
                    fail(IntercomError.timeout, call: id)
                }
                guard case .string(let hello) = try await task.receive() else {
                    throw IntercomError.invalidMessage
                }
                try IntercomWire.readControl(hello)
                guard current == id else { return }
                readyTimeout?.cancel()
                // Opening Live never activates the microphone. Start capture only
                // after the visitor's audio session is available on the bridge.
                let voice = IntercomAudio()
                audio = voice
                let frames: IntercomAudio.MicrophoneFrames
                do { frames = try await voice.start() }
                catch {
                    log.error("Audio did not start: \(String(describing: error), privacy: .public)")
                    throw IntercomError.audioUnavailable
                }
                guard current == id else { return }
                phase = .talking
                sendTask = Task {
                    do {
                        for try await pcm in frames {
                            guard current == id, !Task.isCancelled else { return }
                            try await task.send(.data(pcm))
                        }
                    } catch { fail(error, call: id) }
                }
                while current == id {
                    let message = try await task.receive()
                    guard current == id else { return }
                    switch message {
                    case .data(let bytes): try voice.play(bytes)
                    case .string(let control): try IntercomWire.readControl(control)
                    @unknown default: throw IntercomError.invalidMessage
                    }
                }
            } catch { fail(error, call: id) }
        }
    }

    func end() {
        current = nil
        audio?.stop()
        audio = nil
        socket?.cancel(with: .goingAway, reason: nil)
        socket = nil
        readyTimeout?.cancel()
        receiveTask?.cancel()
        sendTask?.cancel()
        readyTimeout = nil
        receiveTask = nil
        sendTask = nil
        phase = .idle
    }

    func interrupted() {
        if let current { fail(IntercomError.interrupted, call: current) }
    }

    private func fail(_ error: Error, call id: UUID) {
        guard current == id else { return }
        let status = (socket?.response as? HTTPURLResponse)?.statusCode
        log.error("Call ended, HTTP \(status.map(String.init) ?? "none"): \(String(describing: error), privacy: .public)")
        var failure = error
        if !(error is IntercomError), let socket {
            switch status {
            case 401, 403: failure = IntercomError.signIn
            case 404, 405, 502, 503: failure = IntercomError.unavailable
            case 409, 429: failure = IntercomError.busy
            default:
                if socket.closeCode == .normalClosure || socket.closeCode == .goingAway {
                    failure = IntercomError.server("The doorbell ended the call.")
                }
            }
        }
        end()
        if case IntercomError.denied = error { phase = .denied }
        else { phase = .failed(failure.localizedDescription) }
    }
}
