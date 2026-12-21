// Isolated packet-level integration check. This does not import the Ring client
// login, contact Ring, or start a camera. Run with Docker --network none.
import assert from 'node:assert/strict'
import { once } from 'node:events'
import { mkdtemp, rm, stat } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { WebSocket } from 'ws'
import { ReplaySubject } from 'rxjs'
import { WeriftPeerConnection } from '../lib/streaming/peer-connection.js'
import { StreamingSession } from '../lib/streaming/streaming-session.js'
import { serveIntercom } from './worker.mjs'
import { audioCodecs, startDecoder, startEncoder } from './media.mjs'

const directory = await mkdtemp(path.join(tmpdir(), 'ringoff-audio-'))
process.env.INTERCOM_SOCKET_DIR = directory
const address = 'ws+unix://' + directory + '/fixture.sock:/'
let active
const server = await serveIntercom(directory, 'FIXTURE', () => active)
assert.equal((await stat(path.join(directory, 'fixture.sock'))).mode & 0o777, 0o660)

function tone(frequency) {
    let sample = 0
    return () => {
        const frame = Buffer.alloc(640)
        for (let i = 0; i < frame.length; i += 2) {
            frame.writeInt16LE(Math.round(9000 * Math.sin(2 * Math.PI * frequency * sample++ / 16000)), i)
        }
        return frame
    }
}

function measuredTone(frame, frequency) {
    let re = 0, im = 0
    for (let i = 0; i < frame.length / 2; i++) {
        const angle = (2 * Math.PI * frequency * i) / 16000
        const value = frame.readInt16LE(i * 2)
        re += value * Math.cos(angle)
        im += value * Math.sin(angle)
    }
    return Math.hypot(re, im) / (frame.length / 2) > 1200
}

async function until(condition, description) {
    for (let i = 0; i < 180; i++) {
        if (condition()) return
        await delay(100)
    }
    throw new Error('Timed out waiting for ' + description)
}

async function check(opus) {
    const codec = { id: opus ? 111 : 0, opus, rate: opus ? 48000 : 8000 }
    const encoding = opus ? 'opus/48000/2' : 'PCMU/8000'
    const sdp = ['v=0', 'm=audio 9 UDP/TLS/RTP/SAVPF ' + codec.id, 'a=sendrecv',
        'a=rtpmap:' + codec.id + ' ' + encoding, ''].join('\r\n')
    assert.deepEqual(audioCodecs(sdp), [codec])
    const controller = new AbortController()
    const { signal } = controller
    const peer = new WeriftPeerConnection()
    const source = {
        pc: peer, onAudioRtp: peer.onAudioRtp, onVideoRtp: peer.onVideoRtp,
        onCallAnswered: new ReplaySubject(1), onCallEnded: new ReplaySubject(1),
        onCameraConnected: new ReplaySubject(1), sessionId: 'fixture', stop: () => peer.close(),
        sendSessionMessage(method, body) {
            assert.equal(method, 'camera_options')
            assert.deepEqual(body, { stealth_mode: false })
            enabled++
        }
    }
    const session = new StreamingSession({ id: 123, name: 'Fixture' }, source)
    let ready = false, enabled = 0, toPhone = 0, toDoor = 0, returnPackets = 0
    let failure
    const fail = error => { failure ??= error }
    let phone, second, arrivalTimer, micTimer
    try {
        // The remote test microphone and the test doorbell speaker each use a
        // separate real FFmpeg codec instance. Distinct tones check direction.
        const decodeMic = await startDecoder(codec, signal, frame => {
            if (measuredTone(frame, 850)) toDoor++
        }, fail)
        peer.returnAudioTrack.onReceiveRtp.subscribe(packet => {
            assert.equal(packet.header.payloadType, codec.id)
            returnPackets++
            decodeMic(packet)
        })
        const sendVisitor = await startEncoder(codec, signal, packet => source.onAudioRtp.next(packet), fail)
        const visitor = tone(450), microphone = tone(850)
        active = session
        source.onCallAnswered.next(sdp)
        source.onCameraConnected.next()
        peer.onConnectionState.next('connected')
        arrivalTimer = setInterval(() => sendVisitor(visitor()), 20)

        phone = new WebSocket(address)
        phone.on('error', fail)
        phone.on('message', (data, binary) => {
            if (binary) {
                assert.equal(data.length, 640)
                if (measuredTone(data, 450)) toPhone++
            } else {
                const status = JSON.parse(data)
                if (status.type === 'ready') ready = true
                if (status.type === 'error' && !session.hasEnded) fail(new Error(status.message))
            }
        })
        await until(() => { if (failure) throw failure; return ready && toPhone >= 4 }, 'visitor audio on the iPhone')
        assert.equal(enabled, 0)
        assert.equal(returnPackets, 0)

        second = new WebSocket(address)
        const [busy] = await once(second, 'message')
        assert.equal(JSON.parse(busy).type, 'error')
        micTimer = setInterval(() => {
            if (phone.readyState === WebSocket.OPEN) phone.send(microphone())
        }, 20)
        await until(() => { if (failure) throw failure; return toDoor >= 12 }, 'iPhone speech on the Ring return track')
        assert.equal(enabled, 1)
        assert(toPhone >= 8)

        if (opus) {
            const closed = once(phone, 'close')
            session.stop()
            await closed
        } else {
            const closed = once(phone, 'close')
            phone.close()
            await closed
            assert.equal(session.hasEnded, false, 'Hanging up must preserve live video')
        }
        const count = returnPackets
        await delay(150)
        assert.equal(returnPackets, count, 'No microphone audio may follow disconnect')
        console.log(encoding + ': visitor PCM and microphone RTP tones verified; speaker activation and hang-up verified.')
    } finally {
        active = undefined
        clearInterval(arrivalTimer)
        clearInterval(micTimer)
        controller.abort()
        phone?.terminate()
        second?.terminate()
        session.stop()
    }
}

try { await check(true); await check(false) }
finally {
    server.close()
    await rm(directory, { recursive: true, force: true })
}
