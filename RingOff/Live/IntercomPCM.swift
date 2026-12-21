import AVFAudio
import Foundation

enum IntercomError: LocalizedError {
    case unavailableCamera, requiresHTTPS, signIn, denied, unavailable, busy
    case timeout, invalidMessage, audioUnavailable, interrupted, server(String)

    var errorDescription: String? {
        switch self {
        case .unavailableCamera: return "Talk is unavailable for this camera."
        case .requiresHTTPS: return "Use your secure Ring Off address to talk from outside your network."
        case .signIn: return "Sign in to a password-protected Ring Off server to use Talk."
        case .denied: return "Allow microphone access for Ring Off in iPhone Settings."
        case .unavailable: return "The intercom is unavailable on this Ring Off server."
        case .busy: return "The doorbell is already in a call. Try again in a moment."
        case .timeout: return "The doorbell didn’t answer. Try again."
        case .invalidMessage: return "The intercom sent audio in an unexpected format."
        case .audioUnavailable: return "The microphone or speaker is unavailable. Check your audio connection."
        case .interrupted: return "Your audio connection changed. Tap Talk to reconnect."
        case .server(let message): return message
        }
    }
}

enum IntercomWire {
    static let sampleRate = 16_000.0
    static let framesPerPacket = 320
    static let maxPacketBytes = 4096

    private struct Control: Decodable {
        let type: String
        let message: String?
    }

    static func readControl(_ text: String) throws {
        guard text.utf8.count <= maxPacketBytes,
              let control = try? JSONDecoder().decode(Control.self, from: Data(text.utf8)) else {
            throw IntercomError.invalidMessage
        }
        switch control.type {
        case "ready": return
        case "error":
            let message = control.message?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            throw IntercomError.server(message.isEmpty ? "The doorbell ended the call." : String(message.prefix(240)))
        default: throw IntercomError.invalidMessage
        }
    }

    static func playbackBuffer(_ data: Data, format: AVAudioFormat) throws -> AVAudioPCMBuffer {
        guard !data.isEmpty, data.count <= maxPacketBytes, data.count.isMultiple(of: 2) else {
            throw IntercomError.invalidMessage
        }
        let frames = AVAudioFrameCount(data.count / 2)
        guard let buffer = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: frames),
              let samples = buffer.floatChannelData?[0] else { throw IntercomError.audioUnavailable }
        buffer.frameLength = frames
        data.withUnsafeBytes { bytes in
            for i in 0..<Int(frames) {
                let bits = bytes.loadUnaligned(fromByteOffset: 2 * i, as: Int16.self)
                samples[i] = Float(Int16(littleEndian: bits)) / 32768
            }
        }
        return buffer
    }
}

/// Used only on this tap's serial audio callback. All Apple mobile CPUs use
/// little-endian PCM. A converter keeps resampling state across tap buffers.
final class IntercomCapture: @unchecked Sendable {
    private var converter: AVAudioConverter
    private let format: AVAudioFormat
    private var remainder = Data()
    private var pendingInput: AVAudioPCMBuffer?

    init(input: AVAudioFormat) throws {
        guard input.sampleRate > 0, input.channelCount > 0,
              let format = AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: IntercomWire.sampleRate,
                                         channels: 1, interleaved: false),
              let converter = AVAudioConverter(from: input, to: format) else {
            throw IntercomError.audioUnavailable
        }
        self.converter = converter
        self.format = format
        converter.primeMethod = .none
    }

    func convert(_ input: AVAudioPCMBuffer, emit: (Data) -> Void) throws {
        guard input.frameLength > 0 else { return }
        if input.format != converter.inputFormat {
            // The tap's format can differ from the one read before the engine
            // started, for example after a route change. Keep the partial packet.
            guard let next = AVAudioConverter(from: input.format, to: format) else {
                throw IntercomError.audioUnavailable
            }
            next.primeMethod = .none
            converter = next
        }
        let capacity = ceil(Double(input.frameLength) * format.sampleRate / input.format.sampleRate) + 64
        guard capacity < 1_000_000,
              let output = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: AVAudioFrameCount(capacity)) else {
            throw IntercomError.audioUnavailable
        }
        pendingInput = input
        defer { pendingInput = nil }
        var failure: NSError?
        let result = converter.convert(to: output, error: &failure) { [self] _, status in
            guard let next = pendingInput else {
                status.pointee = .noDataNow
                return nil
            }
            pendingInput = nil
            status.pointee = .haveData
            return next
        }
        guard result != .error, failure == nil, let samples = output.int16ChannelData?[0] else {
            throw IntercomError.audioUnavailable
        }
        remainder.append(UnsafeRawBufferPointer(start: samples, count: Int(output.frameLength) * 2)
            .bindMemory(to: UInt8.self))
        let size = 2 * IntercomWire.framesPerPacket
        while remainder.count >= size {
            emit(Data(remainder.prefix(size)))
            remainder.removeFirst(size)
        }
    }
}
