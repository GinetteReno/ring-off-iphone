import http from 'node:http'
import net from 'node:net'
import { chmod, lstat, unlink } from 'node:fs/promises'
import path from 'node:path'
import { once } from 'node:events'
import { setTimeout as delay } from 'node:timers/promises'
import { parentPort } from 'node:worker_threads'
import { filter, firstValueFrom, fromEvent, takeUntil } from 'rxjs'
import { WebSocket, WebSocketServer } from 'ws'
import { audioCodecs, cameraSender, pcmFrameBytes, startDecoder, startEncoder } from './media.mjs'

// ring-mqtt prints these as [ring-wrtc] lines for the camera. The fixture has no parent.
const note = text => parentPort?.postMessage({ type: 'log_info', data: 'Intercom: ' + text })

async function clearStaleSocket(file) {
    let existing
    try { existing = await lstat(file) } catch (error) {
        if (error.code === 'ENOENT') return
        throw error
    }
    if (!existing.isSocket()) throw new Error('Intercom path is occupied.')
    const probe = net.createConnection(file)
    try {
        await once(probe, 'connect')
        throw new Error('The camera already has an intercom listener.')
    } catch (error) {
        if (error.code !== 'ECONNREFUSED') throw error
        const current = await lstat(file)
        if (!current.isSocket() || current.ino !== existing.ino || current.dev !== existing.dev) {
            throw new Error('Intercom socket changed during startup.')
        }
        await unlink(file)
    } finally { probe.destroy() }
}

export async function serveIntercom(directory, deviceID, currentStream) {
    const id = String(deviceID ?? '').toLowerCase()
    if (!path.isAbsolute(directory) || !/^[a-z0-9_-]{1,80}$/.test(id)) throw new Error('Invalid intercom path.')
    const file = path.join(directory, id + '.sock')
    const parent = await lstat(directory)
    if (!parent.isDirectory() || (parent.mode & 0o007)) throw new Error('The intercom directory must be private.')
    await clearStaleSocket(file)

    const server = http.createServer((_request, response) => { response.writeHead(404).end() })
    const clients = new WebSocketServer({ noServer: true, maxPayload: 4096, perMessageDeflate: false })
    let inUse = false
    server.on('upgrade', (request, socket, head) => {
        if (request.url !== '/' || request.method !== 'GET') { socket.destroy(); return }
        clients.handleUpgrade(request, socket, head, ws => {
            ws.on('error', () => {})
            if (inUse) {
                note('refused a second phone during a call')
                ws.send(JSON.stringify({ type: 'error', message: 'Someone is already talking to this camera.' }))
                ws.close(1008)
                return
            }
            inUse = true
            note('phone connected')
            const release = () => { inUse = false }
            attend(ws, currentStream, release)
        })
    })
    server.listen(file)
    await once(server, 'listening')
    try { await chmod(file, 0o660) }
    catch (error) { server.close(); throw error }
    return server
}

function attend(ws, currentStream, release) {
    const controller = new AbortController()
    const { signal } = controller
    const events = fromEvent(signal, 'abort')
    let stream
    let ready = false
    let speaking = false
    let writePCM
    let lastInput = Date.now()
    const opened = Date.now()
    const silence = Buffer.alloc(pcmFrameBytes)

    function close(message) {
        if (signal.aborted) return
        note((message || 'The phone hung up.') + ' (' + Math.round((Date.now() - opened) / 1000) + ' s)')
        controller.abort()
        clearTimeout(setupDeadline)
        clearInterval(monitor)
        release()
        if (ws.readyState === WebSocket.OPEN) {
            if (message) ws.send(JSON.stringify({ type: 'error', message }))
            ws.close(message ? 1011 : 1000)
        }
    }
    const setupDeadline = setTimeout(() => close('The live camera audio did not become ready in time.'), 40_000)
    const monitor = setInterval(() => {
        if (stream && (stream.hasEnded || stream !== currentStream())) close('The live camera session ended.')
        else if (ready && Date.now() - lastInput > 12_000) close('The microphone stopped sending audio.')
    }, 300)
    ws.once('close', () => close())
    ws.once('error', () => close())
    ws.on('message', (data, binary) => {
        if (signal.aborted) return
        if (!ready || !binary || !data.length || data.length > 4096 || data.length % pcmFrameBytes !== 0) {
            close('Expected 20 ms mono microphone audio after the camera was ready.')
            return
        }
        try {
            if (!speaking) {
                // This is the camera_options command used by the installed Ring client.
                // Only send it after camera_connected and actual foreground mic input.
                if (!stream.connection.sessionId || stream.connection.hasEnded) throw new Error()
                stream.connection.sendSessionMessage('camera_options', { stealth_mode: false })
                speaking = true
                note('phone audio is going to the doorbell speaker')
            }
            lastInput = Date.now()
            writePCM(data)
        } catch { close('Could not send microphone audio to the camera.') }
    })
    const waitFor = (observable, match = () => true) => {
        signal.throwIfAborted()
        return firstValueFrom(observable.pipe(filter(match), takeUntil(events)))
    }
    async function start() {
        while (!(stream = currentStream()) || stream.hasEnded) {
            stream = undefined
            await delay(100, undefined, { signal })
        }
        const ended = stream.onCallEnded.subscribe(() => close('The live camera session ended.'))
        signal.addEventListener('abort', () => ended.unsubscribe(), { once: true })
        const [sdp] = await Promise.all([
            waitFor(stream.connection.onCallAnswered),
            waitFor(stream.connection.onCameraConnected),
            waitFor(stream.connection.pc.onConnectionState, state => state === 'connected')
        ])
        signal.throwIfAborted()
        const codecs = audioCodecs(sdp)
        const firstPacket = await waitFor(stream.onAudioRtp, packet => codecs.some(codec => codec.id === packet.header.payloadType))
        const received = codecs.find(codec => codec.id === firstPacket.header.payloadType)
        const track = stream.connection.pc.returnAudioTrack
        if (!track || typeof track.writeRtp !== 'function') throw new Error('The return audio track is unavailable.')
        const sent = track.codec ? codecs.find(codec => codec.id === track.codec.payloadType) : codecs[0]
        if (!sent) throw new Error('The return audio codec is unavailable.')
        const send = cameraSender(track, sent.rate)
        let encodeStarted = false
        let decodeStarted = false
        function checkReady() {
            if (!ready && encodeStarted && decodeStarted && stream.connection.sessionId && !signal.aborted) {
                ready = true
                lastInput = Date.now()
                clearTimeout(setupDeadline)
                note('two-way audio ready (' + (received.opus ? 'Opus' : 'PCMU') + ' from the camera, ' +
                    (sent.opus ? 'Opus' : 'PCMU') + ' to the camera)')
                ws.send(JSON.stringify({ type: 'ready' }))
            }
        }
        const fail = error => close(error.message)
        const decode = await startDecoder(received, signal, pcm => {
            decodeStarted = true
            checkReady()
            if (ready && ws.readyState === WebSocket.OPEN && ws.bufferedAmount <= 6400) {
                ws.send(pcm, { binary: true })
            }
        }, fail)
        signal.throwIfAborted()
        const visitor = stream.onAudioRtp.subscribe(decode)
        signal.addEventListener('abort', () => visitor.unsubscribe(), { once: true })
        writePCM = await startEncoder(sent, signal, packet => {
            encodeStarted = true
            checkReady()
            if (speaking && !signal.aborted) send(packet)
        }, fail)
        signal.throwIfAborted()
        const warmup = setInterval(() => {
            if (ready || signal.aborted) { clearInterval(warmup); return }
            try { writePCM(silence) } catch { close('Could not prepare microphone audio.') }
        }, 20)
        signal.addEventListener('abort', () => clearInterval(warmup), { once: true })
    }
    start().catch(error => {
        if (!signal.aborted) note('setup failed: ' + (error?.message ?? error))
        close('Could not prepare two-way audio on the live camera.')
    })
}
