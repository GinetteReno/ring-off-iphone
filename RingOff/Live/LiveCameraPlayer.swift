import ImageIO
import os
import SwiftUI

private let log = Logger(subsystem: Bundle.main.bundleIdentifier ?? "RingOff", category: "live")

struct LiveCameraPlayer: View {
    let request: URLRequest
    /// go2rtc's stream through Ring Off, with sound. Without it, or once it
    /// fails, the view plays Ring Off's MJPEG feed as before.
    var streamRequest: URLRequest? = nil
    var muted = false
    var callActive = false
    var onAuthenticationRequired: () -> Void = {}
    var onFrame: (CGImage) -> Void = { _ in }
    /// Whether the picture has sound the speaker button can silence.
    var onSound: (Bool) -> Void = { _ in }

    @Environment(\.scenePhase) private var scenePhase
    @State private var frame: CGImage?
    @State private var failure: String?
    @State private var attempt = 0
    /// After the go2rtc stream fails once, MJPEG plays for the rest of this live view.
    @State private var useMJPEG = false
    @State private var player: LiveStreamPlayer?
    @State private var playing = false

    private struct Playback: Equatable {
        var request: URLRequest
        var stream: URLRequest?
        var foreground: Bool
        var attempt: Int
    }

    var body: some View {
        ZStack {
            Color.black
            if let failure {
                VStack(spacing: 10) {
                    Text(failure).font(.callout).multilineTextAlignment(.center)
                    Button("Try again") { attempt += 1 }
                        .buttonStyle(.bordered)
                }
                .padding()
            } else if let player {
                LiveVideoSurface(layer: player.displayLayer)
                if !playing { connecting }
            } else if let frame {
                Image(decorative: frame, scale: 1)
                    .resizable()
                    .scaledToFit()
                    .accessibilityLabel("Live camera video")
            } else {
                connecting
            }
        }
        .foregroundStyle(.white)
        .task(id: Playback(request: request, stream: useMJPEG ? nil : streamRequest,
                           foreground: scenePhase == .active, attempt: attempt)) {
            frame = nil
            failure = nil
            playing = false
            guard scenePhase == .active, !Task.isCancelled else { return }
            if !useMJPEG, let streamRequest {
                await playStream(streamRequest)
                return
            }
            onSound(false)
            let (frames, session) = MJPEGConnection.open(request)
            defer { session.invalidateAndCancel() }
            do {
                for try await image in frames {
                    try Task.checkCancellation()
                    frame = image
                    onFrame(image)
                }
            } catch {
                guard !Task.isCancelled else { return }
                frame = nil
                if case LiveStreamError.signInRequired = error { onAuthenticationRequired() }
                failure = error.localizedDescription
            }
        }
        .onChange(of: muted) { _, value in player?.setMuted(value) }
        .onChange(of: callActive) { _, value in player?.setCallActive(value) }
    }

    private var connecting: some View {
        VStack(spacing: 10) {
            ProgressView().tint(.white)
            Text("Connecting to camera…").font(.callout)
        }
    }

    private func playStream(_ request: URLRequest) async {
        let stream = LiveStreamPlayer()
        stream.setMuted(muted)
        stream.setCallActive(callActive)
        player = stream
        defer {
            player = nil
            playing = false
        }
        do {
            try await stream.run(request: request) { event in
                switch event {
                case .playing: playing = true
                case .frame(let image): onFrame(image)
                case .sound(let available): onSound(available)
                }
            }
        } catch {
            guard !Task.isCancelled else { return }
            if case LiveStreamError.signInRequired = error {
                onSound(false)
                onAuthenticationRequired()
                failure = error.localizedDescription
                return
            }
            log.notice("Live stream fell back to MJPEG: \(String(describing: error), privacy: .public)")
            onSound(false)
            useMJPEG = true
        }
    }
}

/// URLSession calls the delegate on its serial queue. Decode off the main thread
/// and keep only the freshest frame if the display falls behind.
private final class MJPEGConnection: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    typealias Frames = AsyncThrowingStream<CGImage, Error>
    private let output: Frames.Continuation
    private var parser = MJPEGParser()
    private var deliveredFrame = false

    private init(output: Frames.Continuation) {
        self.output = output
    }

    static func open(_ source: URLRequest) -> (Frames, URLSession) {
        let (frames, continuation) = Frames.makeStream(bufferingPolicy: .bufferingNewest(1))
        let configuration = URLSessionConfiguration.ephemeral
        configuration.httpCookieStorage = nil
        configuration.urlCache = nil
        let connection = MJPEGConnection(output: continuation)
        let session = URLSession(configuration: configuration, delegate: connection, delegateQueue: nil)
        var request = source
        request.cachePolicy = .reloadIgnoringLocalCacheData
        // Battery cameras may take a full minute to wake, even on the LAN.
        request.timeoutInterval = 90
        session.dataTask(with: request).resume()
        return (frames, session)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        guard let from = task.originalRequest?.url, let to = request.url,
              from.scheme == to.scheme, from.host == to.host, from.port == to.port else {
            completionHandler(nil)
            return
        }
        completionHandler(request)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask,
                    didReceive response: URLResponse,
                    completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        do {
            if let http = response as? HTTPURLResponse {
                switch http.statusCode {
                case 200..<300: break
                case 401, 403: throw LiveStreamError.signInRequired
                default: throw LiveStreamError.unavailable
                }
            }
            guard let mime = response.mimeType?.lowercased(),
                  ["multipart/x-mixed-replace", "image/jpeg"].contains(mime) else {
                throw LiveStreamError.invalidStream
            }
            completionHandler(.allow)
        } catch {
            output.finish(throwing: error)
            completionHandler(.cancel)
        }
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        do {
            try parser.append(data) { try emit($0) }
        } catch {
            output.finish(throwing: error)
            dataTask.cancel()
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        output.finish(throwing: error ?? (deliveredFrame ? LiveStreamError.ended : .unavailable))
    }

    private func emit(_ data: Data) throws {
        guard let source = CGImageSourceCreateWithData(data as CFData, nil),
              let image = CGImageSourceCreateThumbnailAtIndex(source, 0, [
                  kCGImageSourceCreateThumbnailFromImageAlways: true,
                  kCGImageSourceThumbnailMaxPixelSize: 2048,
                  kCGImageSourceShouldCacheImmediately: true
              ] as CFDictionary)
        else { throw LiveStreamError.invalidStream }
        deliveredFrame = true
        output.yield(image)
    }
}
