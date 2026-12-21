import CoreMedia
import Foundation

/// Reads go2rtc's MSE stream: one init segment (ftyp + moov), then a
/// moof + mdat pair per frame. Only what the live player needs is parsed:
/// H.264 video and AAC audio.
struct FMP4Demuxer {
    enum Kind { case video, audio }

    struct Track {
        let id: UInt32
        let kind: Kind
        let timescale: Int32
        /// SPS then PPS from avcC, for video.
        var parameterSets: [Data] = []
        /// The ES descriptor from esds and the AudioSpecificConfig inside it, for audio.
        var audioDescriptor: Data?
        var audioConfig: Data?
    }

    struct Sample {
        let kind: Kind
        let data: Data
        let time: CMTime
        let duration: CMTime
        let isKeyframe: Bool
    }

    enum Failure: Error { case malformed(String), unsupported }

    private(set) var tracks: [UInt32: Track] = [:]
    private var nextDecodeTime: [UInt32: Int64] = [:]

    var videoTrack: Track? { tracks.values.first { $0.kind == .video } }
    var audioTrack: Track? { tracks.values.first { $0.kind == .audio } }

    mutating func readInit(_ data: Data) throws {
        let bytes = Bytes(data)
        guard let moov = try bytes.boxes(in: 0..<bytes.count).first(where: { $0.type == "moov" }) else {
            throw Failure.malformed("no moov")
        }
        for trak in try bytes.boxes(in: moov.body) where trak.type == "trak" {
            if let track = try readTrack(bytes, trak) { tracks[track.id] = track }
        }
        guard videoTrack != nil else { throw Failure.unsupported }
    }

    private func readTrack(_ bytes: Bytes, _ trak: Box) throws -> Track? {
        let tkhd = try bytes.child(trak, "tkhd"), mdia = try bytes.child(trak, "mdia")
        let id = try bytes.u32(tkhd.body.lowerBound + (bytes.u8(tkhd.body.lowerBound) == 1 ? 20 : 12))
        let mdhd = try bytes.child(mdia, "mdhd")
        let timescale = try bytes.u32(mdhd.body.lowerBound + (bytes.u8(mdhd.body.lowerBound) == 1 ? 20 : 12))
        let hdlr = try bytes.child(mdia, "hdlr")
        let handler = try bytes.string(hdlr.body.lowerBound + 8, 4)
        let stbl = try bytes.child(try bytes.child(mdia, "minf"), "stbl")
        let stsd = try bytes.child(stbl, "stsd")
        guard let entry = try bytes.boxes(in: (stsd.body.lowerBound + 8)..<stsd.end).first,
              timescale > 0, timescale <= UInt32(Int32.max) else { return nil }
        switch (handler, entry.type) {
        case ("vide", "avc1"), ("vide", "avc3"):
            var track = Track(id: id, kind: .video, timescale: Int32(timescale))
            // A visual sample entry has 78 bytes of fields before its child boxes.
            if let avcC = try bytes.boxes(in: (entry.body.lowerBound + 78)..<entry.end).first(where: { $0.type == "avcC" }) {
                track.parameterSets = try Self.parameterSets(avcC: bytes, avcC.body)
            }
            return track
        case ("soun", "mp4a"):
            var track = Track(id: id, kind: .audio, timescale: Int32(timescale))
            // An audio sample entry has 28 bytes of fields before its child boxes.
            if let esds = try bytes.boxes(in: (entry.body.lowerBound + 28)..<entry.end).first(where: { $0.type == "esds" }) {
                let descriptor = (esds.body.lowerBound + 4)..<esds.end
                track.audioDescriptor = bytes.data(descriptor)
                track.audioConfig = try Self.audioSpecificConfig(bytes, descriptor)
            }
            return track.audioConfig == nil ? nil : track
        default:
            return nil
        }
    }

    mutating func samples(in fragment: Data) throws -> [Sample] {
        let bytes = Bytes(fragment)
        let top = try bytes.boxes(in: 0..<bytes.count)
        var samples: [Sample] = []
        for (index, moof) in top.enumerated() where moof.type == "moof" {
            guard let mdat = top[(index + 1)...].first(where: { $0.type == "mdat" }) else {
                throw Failure.malformed("moof without mdat")
            }
            for traf in try bytes.boxes(in: moof.body) where traf.type == "traf" {
                samples += try readTrackFragment(bytes, traf, moof: moof, mdat: mdat)
            }
        }
        return samples
    }

    private mutating func readTrackFragment(_ bytes: Bytes, _ traf: Box, moof: Box, mdat: Box) throws -> [Sample] {
        let tfhd = try bytes.child(traf, "tfhd")
        let tfhdFlags = try bytes.u32(tfhd.body.lowerBound) & 0xffffff
        let trackID = try bytes.u32(tfhd.body.lowerBound + 4)
        var p = tfhd.body.lowerBound + 8
        var base = moof.start
        if tfhdFlags & 0x1 != 0 { base = Int(try bytes.u64(p)); p += 8 }
        if tfhdFlags & 0x2 != 0 { p += 4 }
        var defaultDuration: UInt32 = 0, defaultSize: UInt32 = 0, defaultFlags: UInt32 = 0
        if tfhdFlags & 0x8 != 0 { defaultDuration = try bytes.u32(p); p += 4 }
        if tfhdFlags & 0x10 != 0 { defaultSize = try bytes.u32(p); p += 4 }
        if tfhdFlags & 0x20 != 0 { defaultFlags = try bytes.u32(p) }
        guard let track = tracks[trackID] else { return [] }

        var decodeTime = nextDecodeTime[trackID] ?? 0
        if let tfdt = try bytes.boxes(in: traf.body).first(where: { $0.type == "tfdt" }) {
            decodeTime = try bytes.u8(tfdt.body.lowerBound) == 1
                ? Int64(bitPattern: try bytes.u64(tfdt.body.lowerBound + 4))
                : Int64(try bytes.u32(tfdt.body.lowerBound + 4))
        }
        let trun = try bytes.child(traf, "trun")
        let version = try bytes.u8(trun.body.lowerBound)
        let flags = try bytes.u32(trun.body.lowerBound) & 0xffffff
        let count = Int(try bytes.u32(trun.body.lowerBound + 4))
        var q = trun.body.lowerBound + 8
        var offset = mdat.body.lowerBound
        if flags & 0x1 != 0 { offset = base + Int(Int32(bitPattern: try bytes.u32(q))); q += 4 }
        var firstFlags: UInt32?
        if flags & 0x4 != 0 { firstFlags = try bytes.u32(q); q += 4 }
        guard count >= 0, count < 10_000 else { throw Failure.malformed("sample count") }

        var samples: [Sample] = []
        for index in 0..<count {
            var duration = defaultDuration, size = defaultSize, sampleFlags = defaultFlags
            var compositionOffset: Int64 = 0
            if index == 0, let firstFlags { sampleFlags = firstFlags }
            if flags & 0x100 != 0 { duration = try bytes.u32(q); q += 4 }
            if flags & 0x200 != 0 { size = try bytes.u32(q); q += 4 }
            if flags & 0x400 != 0 { sampleFlags = try bytes.u32(q); q += 4 }
            if flags & 0x800 != 0 {
                let raw = try bytes.u32(q)
                compositionOffset = version == 0 ? Int64(raw) : Int64(Int32(bitPattern: raw))
                q += 4
            }
            let range = offset..<(offset + Int(size))
            guard size > 0, range.upperBound <= mdat.end, range.lowerBound >= mdat.body.lowerBound else {
                throw Failure.malformed("sample outside mdat")
            }
            samples.append(Sample(
                kind: track.kind, data: bytes.data(range),
                time: CMTime(value: decodeTime + compositionOffset, timescale: track.timescale),
                duration: CMTime(value: Int64(duration), timescale: track.timescale),
                // sample_is_non_sync_sample
                isKeyframe: sampleFlags & 0x10000 == 0))
            offset = range.upperBound
            decodeTime += Int64(duration)
        }
        nextDecodeTime[trackID] = decodeTime
        return samples
    }

    /// SPS and PPS carried in front of a keyframe (length-prefixed NAL units).
    /// Ring's in-band sets can differ from the ones in the init segment.
    static func parameterSets(inKeyframe sample: Data) -> [Data] {
        let bytes = Bytes(sample)
        var sps: [Data] = [], pps: [Data] = []
        var p = 0
        while p + 4 <= bytes.count, let length = try? Int(bytes.u32(p)), length > 0, p + 4 + length <= bytes.count {
            switch (try? bytes.u8(p + 4)).map({ $0 & 0x1f }) {
            case 7: sps.append(bytes.data((p + 4)..<(p + 4 + length)))
            case 8: pps.append(bytes.data((p + 4)..<(p + 4 + length)))
            default: break
            }
            p += 4 + length
        }
        return sps.isEmpty || pps.isEmpty ? [] : sps + pps
    }

    private static func parameterSets(avcC bytes: Bytes, _ body: Range<Int>) throws -> [Data] {
        var p = body.lowerBound + 5
        var sets: [Data] = []
        let spsCount = Int(try bytes.u8(p) & 0x1f); p += 1
        for _ in 0..<spsCount {
            let length = Int(try bytes.u16(p)); sets.append(bytes.data((p + 2)..<(p + 2 + length))); p += 2 + length
        }
        let ppsCount = Int(try bytes.u8(p)); p += 1
        for _ in 0..<ppsCount {
            let length = Int(try bytes.u16(p)); sets.append(bytes.data((p + 2)..<(p + 2 + length))); p += 2 + length
        }
        guard p <= body.upperBound else { throw Failure.malformed("avcC") }
        return sets
    }

    /// ES_Descriptor > DecoderConfigDescriptor > DecoderSpecificInfo.
    private static func audioSpecificConfig(_ bytes: Bytes, _ range: Range<Int>) throws -> Data? {
        func descriptor(at p: Int) throws -> (tag: UInt8, body: Range<Int>) {
            var q = p + 1, length = 0
            for _ in 0..<4 {
                let byte = try bytes.u8(q); q += 1
                length = length << 7 | Int(byte & 0x7f)
                if byte & 0x80 == 0 { break }
            }
            guard q + length <= range.upperBound else { throw Failure.malformed("esds") }
            return (try bytes.u8(p), q..<(q + length))
        }
        let es = try descriptor(at: range.lowerBound)
        guard es.tag == 3 else { return nil }
        var p = es.body.lowerBound + 2
        let esFlags = try bytes.u8(p); p += 1
        if esFlags & 0x80 != 0 { p += 2 }
        if esFlags & 0x40 != 0 { p += 1 + Int(try bytes.u8(p)) }
        if esFlags & 0x20 != 0 { p += 2 }
        let config = try descriptor(at: p)
        guard config.tag == 4, try bytes.u8(config.body.lowerBound) == 0x40 else { return nil } // AAC
        let specific = try descriptor(at: config.body.lowerBound + 13)
        guard specific.tag == 5, !specific.body.isEmpty else { return nil }
        return bytes.data(specific.body)
    }
}

private struct Box {
    let type: String
    let start: Int
    let headerSize: Int
    let end: Int
    var body: Range<Int> { (start + headerSize)..<end }
}

/// Bounds-checked big-endian reads relative to the start of a message.
private struct Bytes {
    private let storage: Data
    init(_ data: Data) { storage = data }
    var count: Int { storage.count }

    func u8(_ offset: Int) throws -> UInt8 {
        guard offset >= 0, offset < count else { throw FMP4Demuxer.Failure.malformed("read past end") }
        return storage[storage.startIndex + offset]
    }
    func u16(_ offset: Int) throws -> UInt16 { UInt16(try u8(offset)) << 8 | UInt16(try u8(offset + 1)) }
    func u32(_ offset: Int) throws -> UInt32 { UInt32(try u16(offset)) << 16 | UInt32(try u16(offset + 2)) }
    func u64(_ offset: Int) throws -> UInt64 { UInt64(try u32(offset)) << 32 | UInt64(try u32(offset + 4)) }
    func string(_ offset: Int, _ length: Int) throws -> String {
        String(decoding: try (0..<length).map { try u8(offset + $0) }, as: UTF8.self)
    }
    func data(_ range: Range<Int>) -> Data {
        storage.subdata(in: (storage.startIndex + range.lowerBound)..<(storage.startIndex + range.upperBound))
    }

    func boxes(in range: Range<Int>) throws -> [Box] {
        var list: [Box] = []
        var p = range.lowerBound
        while p + 8 <= range.upperBound {
            var size = Int(try u32(p)), header = 8
            if size == 1 { size = Int(try u64(p + 8)); header = 16 } else if size == 0 { size = range.upperBound - p }
            guard size >= header, p + size <= range.upperBound else { throw FMP4Demuxer.Failure.malformed("box size") }
            list.append(Box(type: try string(p + 4, 4), start: p, headerSize: header, end: p + size))
            p += size
        }
        return list
    }

    func child(_ box: Box, _ type: String) throws -> Box {
        guard let found = try boxes(in: box.body).first(where: { $0.type == type }) else {
            throw FMP4Demuxer.Failure.malformed("no " + type)
        }
        return found
    }
}
