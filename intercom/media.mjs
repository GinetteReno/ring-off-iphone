// Audio between the iPhone and the existing worker. Both FFmpeg RTP sockets
// bind only to loopback. No Ring credentials or new Ring calls are involved.
import { spawn } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import dgram from 'node:dgram'
import { once } from 'node:events'
import { reservePorts } from '@homebridge/camera-utils'
import ffmpeg from 'ffmpeg-for-homebridge'
import { RtpPacket } from 'werift'

const loopback = '127.0.0.1'
export const pcmFrameBytes = 640
const common = ['-hide_banner', '-nostdin', '-loglevel', 'error']
const sendClocks = new WeakMap()

export function audioCodecs(sdp) {
    const lines = sdp.split(/\r?\n/)
    const index = lines.findIndex(line => line.startsWith('m=audio '))
    if (index < 0) throw new Error('The camera has no audio track.')
    const [, port, , ...types] = lines[index].split(/\s+/)
    const attributes = []
    for (let n = index + 1; n < lines.length && !lines[n].startsWith('m='); n++) attributes.push(lines[n])
    if (port === '0' || attributes.some(line => ['a=inactive', 'a=recvonly', 'a=sendonly'].includes(line))) {
        throw new Error('The camera did not negotiate two-way audio.')
    }
    const codecs = []
    for (const type of types) {
        const id = Number(type)
        if (!Number.isInteger(id) || id < 0 || id > 127) continue
        const mapping = attributes.find(line => line.startsWith('a=rtpmap:' + type + ' '))?.split(/\s+/)[1]?.toUpperCase()
        if (mapping === 'OPUS/48000/2') codecs.push({ id, opus: true, rate: 48000 })
        if (mapping === 'PCMU/8000' || mapping === 'PCMU/8000/1' || (id === 0 && !mapping)) {
            codecs.push({ id, opus: false, rate: 8000 })
        }
    }
    if (!codecs.length) throw new Error('The camera did not offer Opus or PCMU audio.')
    return codecs
}

function requireActive(signal) {
    signal.throwIfAborted()
}

function onAbort(signal, action) {
    if (signal.aborted) action()
    else signal.addEventListener('abort', action, { once: true })
}

async function socket(signal, fail) {
    requireActive(signal)
    const udp = dgram.createSocket('udp4')
    udp.on('error', () => { if (!signal.aborted) fail(new Error('A local audio socket failed.')) })
    udp.bind(0, loopback)
    onAbort(signal, () => { try { udp.close() } catch {} })
    await once(udp, 'listening', { signal })
    return udp
}

function codecProcess(args, signal, fail) {
    requireActive(signal)
    const process = spawn(ffmpeg, common.concat(args), { stdio: ['pipe', 'pipe', 'ignore'] })
    const failed = () => { if (!signal.aborted) fail(new Error('The camera audio converter stopped.')) }
    process.once('error', failed)
    process.once('exit', failed)
    process.stdin.on('error', failed)
    process.stdout.on('error', failed)
    onAbort(signal, () => {
        process.stdin.destroy()
        process.stdout.destroy()
        process.kill('SIGKILL')
    })
    return process
}

export async function startDecoder(codec, signal, onPCM, fail) {
    const [port] = await reservePorts({ count: 2 })
    requireActive(signal)
    const udp = await socket(signal, fail)
    const child = codecProcess([
        '-protocol_whitelist', 'pipe,udp,rtp', '-localaddr', loopback, '-probesize', '32',
        '-analyzeduration', '1', '-max_delay', '50000', '-f', 'sdp', '-i', 'pipe:0',
        '-vn', '-ac', '1', '-ar', '16000', '-c:a', 'pcm_s16le', '-f', 's16le', '-flush_packets', '1', 'pipe:1'
    ], signal, fail)
    const encoding = codec.opus ? 'opus/48000/2' : 'PCMU/8000'
    child.stdin.end(['v=0', 'o=- 0 0 IN IP4 127.0.0.1', 's=Intercom', 'c=IN IP4 127.0.0.1',
        't=0 0', 'm=audio ' + port + ' RTP/AVP ' + codec.id, 'a=rtpmap:' + codec.id + ' ' + encoding, ''].join('\r\n'))
    let tail = Buffer.alloc(0)
    child.stdout.on('data', chunk => {
        const bytes = tail.length ? Buffer.concat([tail, chunk]) : chunk
        let offset = 0
        while (!signal.aborted && offset + pcmFrameBytes <= bytes.length) {
            onPCM(bytes.subarray(offset, offset + pcmFrameBytes))
            offset += pcmFrameBytes
        }
        tail = bytes.subarray(offset)
    })
    return packet => {
        if (signal.aborted || packet.header.payloadType !== codec.id || udp.getSendQueueCount() >= 4) return
        const bytes = packet.serialize()
        udp.send(bytes, port, loopback, err => { if (err && !signal.aborted) fail(new Error('Could not decode camera audio.')) })
    }
}

export async function startEncoder(codec, signal, onRTP, fail) {
    const udp = await socket(signal, fail)
    const codecArgs = codec.opus
        ? ['-c:a', 'libopus', '-application', 'voip', '-frame_duration', '20', '-b:a', '24k', '-ar', '48000', '-ac', '2']
        : ['-c:a', 'pcm_mulaw', '-ar', '8000', '-ac', '1']
    const target = 'rtp://127.0.0.1:' + udp.address().port + '?localaddr=127.0.0.1&pkt_size=' + (codec.opus ? 1200 : 172)
    const child = codecProcess([
        '-probesize', '32', '-analyzeduration', '1', '-f', 's16le', '-ar', '16000', '-ac', '1', '-i', 'pipe:0',
        ...codecArgs, '-payload_type', String(codec.id), '-rtpflags', 'skip_rtcp', '-max_delay', '20000',
        '-flush_packets', '1', '-f', 'rtp', target
    ], signal, fail)
    child.stdout.resume() // FFmpeg prints its SDP here.
    udp.on('message', data => {
        if (signal.aborted || data.length < 12 || (data[0] >>> 6) !== 2 || (data[1] & 127) !== codec.id) return
        try { onRTP(RtpPacket.deSerialize(data)) }
        catch { fail(new Error('Could not send audio through the Ring call.')) }
    })
    return pcm => {
        if (signal.aborted) return
        if (child.stdin.writableLength > 6400) throw new Error('The microphone is sending audio too quickly.')
        child.stdin.write(pcm)
    }
}

// An encoder is new for each push-to-talk call, while the camera's WebRTC
// sender can outlive several calls. Keep its RTP sequence and clock continuous.
export function cameraSender(track, rate) {
    let clock = sendClocks.get(track)
    if (!clock) {
        const seed = randomBytes(10)
        clock = { sequence: seed.readUInt16BE(), timestamp: seed.readUInt32BE(2), ssrc: seed.readUInt32BE(6), end: null }
        sendClocks.set(track, clock)
    }
    let first
    let start
    return packet => {
        if (first === undefined) {
            first = packet.header.timestamp
            const elapsed = clock.end === null ? 0 : Math.max(20, performance.now() - clock.end)
            start = (clock.timestamp + Math.round(elapsed * rate / 1000)) >>> 0
        }
        clock.timestamp = (start + ((packet.header.timestamp - first) >>> 0)) >>> 0
        clock.end = performance.now()
        packet.header.timestamp = clock.timestamp
        packet.header.sequenceNumber = clock.sequence = (clock.sequence + 1) & 65535
        packet.header.ssrc = clock.ssrc
        track.writeRtp(packet)
    }
}
