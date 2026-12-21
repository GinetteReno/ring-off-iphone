import Foundation

/// URLSession can deliver the full multipart body or unwrap its MIME parts.
/// In both cases the JPEG segment lengths let us skip embedded thumbnails
/// without mistaking an inner end-of-image marker for the end of the frame.
struct MJPEGParser {
    private static let startOfImage = Data([0xff, 0xd8])
    private static let maximumFrameLength = 12 * 1024 * 1024
    private var buffer = Data()
    private var offset: Int?

    mutating func append(_ chunk: Data, onFrame: (Data) throws -> Void) throws {
        buffer.append(chunk)
        while !buffer.isEmpty {
            if offset == nil {
                guard let start = buffer.range(of: Self.startOfImage) else {
                    guard buffer.count <= 8192 else { throw LiveStreamError.invalidStream }
                    return
                }
                buffer.removeSubrange(..<start.lowerBound)
                offset = 2
            }

            guard let position = offset, position < buffer.count else { return }
            let start = buffer.startIndex
            guard let marker = buffer[(start + position)...].firstIndex(of: 0xff) else {
                guard buffer.count <= Self.maximumFrameLength else { throw LiveStreamError.invalidStream }
                offset = buffer.count
                return
            }
            guard marker - start < Self.maximumFrameLength else { throw LiveStreamError.invalidStream }
            offset = marker - start
            guard marker + 1 < buffer.endIndex else { return }
            switch buffer[marker + 1] {
            case 0xd9: // End of image.
                let end = marker + 2
                try onFrame(buffer[..<end])
                buffer.removeSubrange(..<end)
                offset = nil
            case 0xff: // Padding before a marker.
                offset = marker - start + 1
            case 0x00, 0x01, 0xd0...0xd7: // Escaped byte, TEM and restart markers.
                offset = marker - start + 2
            case 0xd8: // Nested image outside a length-delimited segment.
                throw LiveStreamError.invalidStream
            default:
                guard marker + 3 < buffer.endIndex else { return }
                let length = Int(buffer[marker + 2]) * 256 + Int(buffer[marker + 3])
                guard length >= 2 else { throw LiveStreamError.invalidStream }
                let next = marker - start + 2 + length
                guard next <= Self.maximumFrameLength else { throw LiveStreamError.invalidStream }
                offset = next
            }
        }
    }
}

enum LiveStreamError: LocalizedError {
    case signInRequired, unavailable, invalidStream, ended

    var errorDescription: String? {
        switch self {
        case .signInRequired: "Sign in to your Ring Off server again."
        case .unavailable: "The camera is unavailable. Check that it is online and try again."
        case .invalidStream: "The server returned an unreadable camera stream."
        case .ended: "The camera stopped streaming."
        }
    }
}
