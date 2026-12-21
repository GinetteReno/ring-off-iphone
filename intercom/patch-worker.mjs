import { createHash } from 'node:crypto'
import { readFileSync, writeFileSync } from 'node:fs'

const manifest = JSON.parse(readFileSync('package.json', 'utf8'))
if (manifest.name !== 'ring-mqtt' || manifest.version !== '5.9.3') {
    throw new Error('The intercom attachment requires ring-mqtt 5.9.3.')
}

const hashes = {
    'devices/camera.js': 'aab968ac2a4ab0127d5cb9a174f7092b5ebf38dca7b6eafd8cc8fb77952cee52',
    'devices/camera-livestream.js': '80c46f19c5c71bd23d26dbcb6ca796756ffde8c769fe94da147e25c8485b3aae',
    'lib/streaming/peer-connection.js': '2981f6fc91a0ffdcadb66a6c4d4b44df952a1eac8c49cd195f32d8413e46ddd7',
    'lib/streaming/webrtc-connection.js': 'f4513ab0e5c8c5023527b984129f9e529df918cf71b292ffbaf84515729fe33a',
    'lib/streaming/streaming-session.js': '5403aacd6eb09662e28412b73f11ee65c2c5fc9dc971706c53eb0a4fca957dbc',
}
const originals = {}
for (const [file, expected] of Object.entries(hashes)) {
    const source = readFileSync(file)
    if (createHash('sha256').update(source).digest('hex') !== expected) {
        throw new Error('Unexpected upstream source in ' + file)
    }
    originals[file] = source.toString('utf8')
}

function edit(file, before, after) {
    const source = originals[file]
    if (source.split(before).length !== 2) throw new Error('Unexpected hook in ' + file)
    originals[file] = source.replace(before, after)
}

edit('devices/camera.js', 'doorbotId: this.device.id,',
     'deviceId: this.deviceId,\n                            doorbotId: this.device.id,')
edit('devices/camera-livestream.js', 'let streamStopping = false', `let streamStopping = false

if (process.env.INTERCOM_SOCKET_DIR) {
    import('../intercom/worker.mjs')
        .then(({ serveIntercom }) => serveIntercom(process.env.INTERCOM_SOCKET_DIR, workerData.deviceId, () => liveStream))
        .catch(() => parentPort.postMessage({type: 'log_error', data: 'Could not start the local intercom socket'}))
}`)
edit('lib/streaming/peer-connection.js', 'import { RTCPeerConnection, RTCRtpCodecParameters }',
     'import { MediaStreamTrack, RTCPeerConnection, RTCRtpCodecParameters }')
edit('lib/streaming/peer-connection.js', "const audioTransceiver = pc.addTransceiver('audio', {", `this.returnAudioTrack = process.env.INTERCOM_SOCKET_DIR ? new MediaStreamTrack({ kind: 'audio' }) : undefined
        const audioTransceiver = pc.addTransceiver(this.returnAudioTrack || 'audio', {`)
// Ring resends packets the Pi asks for again, and they arrive later than the
// 0.1 s FFmpeg waits for SDP input by default. Dropping them damages every
// frame up to the next keyframe, in live video and in recordings.
edit('devices/camera-livestream.js', 'await liveStream.startTranscoding({', `await liveStream.startTranscoding({
            input: ['-max_delay', '500000'],`)
for (const file of ['devices/camera.js', 'devices/camera-livestream.js', 'lib/streaming/peer-connection.js']) {
    writeFileSync(file, originals[file])
}
