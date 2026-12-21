import AVFoundation
import Foundation
import Network

final class RingAPI: Sendable {
    let baseURL: URL
    let session: URLSession
    private let cookieStorage: HTTPCookieStorage
    private let savedSession: RingSessionCookie

    init(baseURL: URL) {
        self.baseURL = baseURL
        let configuration = URLSessionConfiguration.ephemeral
        configuration.requestCachePolicy = .reloadIgnoringLocalCacheData
        configuration.timeoutIntervalForRequest = 20
        // An ephemeral session has a private in-memory cookie jar. In
        // particular, cookies never cross to another server on the same host.
        let storage = configuration.httpCookieStorage!
        cookieStorage = storage
        savedSession = RingSessionCookie(server: baseURL)
        savedSession.restore(into: storage)
        session = URLSession(configuration: configuration, delegate: ServerRedirects(), delegateQueue: nil)
    }

    deinit { session.invalidateAndCancel() }

    static func serverURL(from input: String) throws -> URL {
        let address = input.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !address.isEmpty else { throw RingAPIError.invalidServerURL }
        let absolute = address.contains("://") ? address : "https://" + address
        guard var parts = URLComponents(string: absolute),
              let scheme = parts.scheme?.lowercased(), ["http", "https"].contains(scheme),
              let host = parts.host, !host.isEmpty,
              parts.user == nil, parts.password == nil,
              parts.query == nil, parts.fragment == nil,
              parts.port.map({ (1...65535).contains($0) }) ?? true else {
            throw RingAPIError.invalidServerURL
        }
        parts.scheme = scheme
        parts.host = host.lowercased()
        while parts.percentEncodedPath.hasSuffix("/") { parts.percentEncodedPath.removeLast() }
        guard let url = parts.url else { throw RingAPIError.invalidServerURL }
        return url
    }

    func url(pathComponents: [String]) -> URL {
        pathComponents.reduce(baseURL) { $0.appending(component: $1, directoryHint: .notDirectory) }
    }

    func authStatus() async throws -> AuthStatus {
        try await get(["api", "app", "status"])
    }

    func checkPushSupport() async throws {
        try await sendPushRequest(pushRequest(method: "HEAD"))
    }

    /// Capture the current installation's cookie before a disconnect can clear
    /// its cookie jar. The removal can then finish after the settings screen closes.
    func pushRequest(for device: PushDevice, removing: Bool) throws -> URLRequest {
        var request = pushRequest(method: removing ? "DELETE" : "PUT")
        request.httpBody = try JSONEncoder().encode(device)
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        return request
    }

    private func pushRequest(method: String) -> URLRequest {
        let endpoint = url(pathComponents: ["v1", "device"])
        var request = URLRequest(url: endpoint)
        request.httpMethod = method
        request.httpShouldHandleCookies = false
        if let cookies = cookieStorage.cookies(for: endpoint) {
            request.allHTTPHeaderFields = HTTPCookie.requestHeaderFields(with: cookies)
        }
        return request
    }

    func sendPushRequest(_ request: URLRequest) async throws {
        var request = request
        request.timeoutInterval = 8
        let (_, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else { throw RingAPIError.invalidResponse }
        if http.statusCode == 401 { throw RingAPIError.unauthorized }
        // Ring Off can serve the dashboard HTML at unknown routes.
        guard http.statusCode == 204 else {
            throw RingAPIError.rejected(status: http.statusCode, detail: nil)
        }
    }

    func login(password: String) async throws {
        let address = url(pathComponents: ["api", "app", "login"])
        var request = URLRequest(url: address)
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = try JSONEncoder().encode(["password": password])
        struct LoginResponse: Decodable { let success: Bool }
        let bytes = try await data(for: request, isLogin: true)
        guard (try? JSONDecoder().decode(LoginResponse.self, from: bytes))?.success == true else {
            throw RingAPIError.invalidResponse
        }
        // A reverse proxy can drop Set-Cookie even when the password is right.
        guard try await authStatus().authenticated else { throw RingAPIError.unauthorized }
        if let cookie = cookieStorage.cookies(for: address)?.first(where: { $0.name == RingSessionCookie.name }) {
            savedSession.save(cookie)
        }
    }

    func logout() async throws {
        defer { forgetSession() }
        var request = URLRequest(url: url(pathComponents: ["api", "app", "logout"]))
        request.httpMethod = "POST"
        _ = try await data(for: request)
    }

    func forgetSession() {
        for cookie in cookieStorage.cookies ?? [] { cookieStorage.deleteCookie(cookie) }
        savedSession.remove()
    }

    func cameras() async throws -> [RingCamera] {
        let cameras: [RingCamera] = try await get(["api", "cameras"])
        return cameras.sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
    }

    func cameraStatuses() async throws -> [String: CameraStatus] {
        let devices: [String: CameraStatus] = try await get(["api", "devices"])
        var statuses: [String: CameraStatus] = [:]
        for (deviceID, status) in devices where status.batteryPercent != nil || status.wifiDBm != nil {
            let key = deviceID.lowercased()
            if statuses[key] == nil || key == deviceID { statuses[key] = status }
        }
        return statuses
    }

    func recordings() async throws -> [RingRecording] {
        let clips: [RingRecording] = try await get(["api", "recordings"])
        return clips.sorted { $0.created > $1.created }
    }

    /// Removes the clip's file from the Ring Off server.
    func deleteRecording(_ clip: RingRecording) async throws {
        var request = URLRequest(url: url(pathComponents: ["api", "recordings", clip.deviceID, clip.filename]))
        request.httpMethod = "DELETE"
        do {
            _ = try await data(for: request)
        } catch RingAPIError.rejected(404, _) {
            // Already gone, for example removed by Ring Off's retention sweep.
        }
    }

    func recordingSettings() async throws -> RingRecordingSettings {
        try await get(["api", "settings"])
    }

    /// Downloads a clip with the session cookie to a temporary .mp4 file. The
    /// caller removes the file. Progress runs from 0 to 1 on a background queue.
    func downloadClip(_ clip: RingRecording, progress: @escaping @Sendable (Double) -> Void) async throws -> URL {
        let request = URLRequest(url: recordingURL(for: clip), timeoutInterval: 60)
        let destination = FileManager.default.temporaryDirectory
            .appending(component: "RingOff-\(UUID().uuidString).mp4", directoryHint: .notDirectory)
        let download = ClipDownload()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<URL, Error>) in
                let task = session.downloadTask(with: request) { location, response, error in
                    download.finished()
                    if let error { return continuation.resume(throwing: error) }
                    guard let http = response as? HTTPURLResponse, let location else {
                        return continuation.resume(throwing: RingAPIError.invalidResponse)
                    }
                    switch http.statusCode {
                    case 200..<300:
                        do {
                            try FileManager.default.moveItem(at: location, to: destination)
                            continuation.resume(returning: destination)
                        } catch { continuation.resume(throwing: error) }
                    case 401: continuation.resume(throwing: RingAPIError.unauthorized)
                    default: continuation.resume(throwing: RingAPIError.rejected(status: http.statusCode, detail: nil))
                    }
                }
                download.start(task, progress: progress)
            }
        } onCancel: {
            download.cancel()
        }
    }

    func snapshotURL(for camera: RingCamera) -> URL? {
        guard camera.hasSnapshot, let id = camera.deviceID else { return nil }
        return url(pathComponents: ["api", "snapshot", id])
    }

    /// The server's latest snapshot. Ring Off keeps it in memory until ring-mqtt
    /// publishes another, which for a battery doorbell can be hours later.
    func snapshot(for camera: RingCamera) async throws -> RingSnapshot? {
        guard let url = snapshotURL(for: camera) else { return nil }
        do {
            let (bytes, response) = try await response(for: URLRequest(url: url))
            return RingSnapshot(data: bytes, taken: Self.httpDate(response.value(forHTTPHeaderField: "Last-Modified")))
        } catch RingAPIError.rejected(404, _) {
            return nil
        }
    }

    private static func httpDate(_ text: String?) -> Date? {
        guard let text else { return nil }
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(identifier: "GMT")
        formatter.dateFormat = "EEE, dd MMM yyyy HH:mm:ss zzz"
        return formatter.date(from: text)
    }

    func liveRequest(for camera: RingCamera) -> URLRequest {
        let address = url(pathComponents: ["stream", camera.stream])
        var request = URLRequest(url: address)
        request.httpShouldHandleCookies = false
        if let cookies = cookieStorage.cookies(for: address) {
            request.allHTTPHeaderFields = HTTPCookie.requestHeaderFields(with: cookies)
        }
        return request
    }

    /// go2rtc's stream through Ring Off's signed-in WebSocket at /ws/video. Nil
    /// when the server address does not allow a socket; the MJPEG feed then plays.
    func liveSocketRequest(for camera: RingCamera) -> URLRequest? {
        let endpoint = url(pathComponents: ["ws", "video"])
        guard var parts = URLComponents(url: endpoint, resolvingAgainstBaseURL: false) else { return nil }
        switch parts.scheme {
        case "https": parts.scheme = "wss"
        case "http" where Self.isLocalHost(parts.host ?? ""): parts.scheme = "ws"
        default: return nil
        }
        parts.queryItems = [URLQueryItem(name: "src", value: camera.stream)]
        guard let address = parts.url else { return nil }
        var request = URLRequest(url: address)
        request.timeoutInterval = 90
        request.httpShouldHandleCookies = false
        // Match against the HTTP origin so even Secure cookies are found for WSS.
        if let cookies = cookieStorage.cookies(for: endpoint) {
            request.allHTTPHeaderFields = HTTPCookie.requestHeaderFields(with: cookies)
        }
        return request
    }

    func intercomRequest(for camera: RingCamera) throws -> URLRequest {
        guard let deviceID = camera.deviceID?.lowercased(),
              (1...80).contains(deviceID.utf8.count),
              deviceID.utf8.allSatisfy({ (97...122).contains($0) || (48...57).contains($0) || $0 == 95 || $0 == 45 }) else {
            throw IntercomError.unavailableCamera
        }
        let endpoint = url(pathComponents: ["v1", "intercom", deviceID])
        guard var parts = URLComponents(url: endpoint, resolvingAgainstBaseURL: false) else {
            throw RingAPIError.invalidServerURL
        }
        switch parts.scheme {
        case "https": parts.scheme = "wss"
        case "http" where Self.isLocalHost(parts.host ?? ""): parts.scheme = "ws"
        default: throw IntercomError.requiresHTTPS
        }
        guard let address = parts.url else { throw RingAPIError.invalidServerURL }
        var request = URLRequest(url: address)
        request.timeoutInterval = 90
        request.httpShouldHandleCookies = false
        // Match against the HTTP origin so even Secure cookies are found for WSS.
        guard let cookie = cookieStorage.cookies(for: endpoint)?.first(where: { $0.name == RingSessionCookie.name }) else {
            throw IntercomError.signIn
        }
        request.allHTTPHeaderFields = HTTPCookie.requestHeaderFields(with: [cookie])
        return request
    }

    private static func isLocalHost(_ hostname: String) -> Bool {
        let host = hostname.lowercased().trimmingCharacters(in: CharacterSet(charactersIn: "[]"))
        if host == "localhost" || host.hasSuffix(".local") { return true }
        if let ip = IPv4Address(host) {
            let bytes = [UInt8](ip.rawValue)
            return ip.isLoopback || ip.isLinkLocal || bytes[0] == 10 ||
                (bytes[0] == 172 && (16...31).contains(bytes[1])) ||
                (bytes[0] == 192 && bytes[1] == 168)
        }
        if let ip = IPv6Address(host) {
            return ip.isLoopback || ip.isLinkLocal || (ip.rawValue.first.map { $0 & 0xfe == 0xfc } ?? false)
        }
        return false
    }

    func recordingURL(for clip: RingRecording) -> URL {
        url(pathComponents: ["recordings", "files", clip.deviceID, clip.filename])
    }

    func playerItem(for clip: RingRecording) -> AVPlayerItem {
        AVPlayerItem(asset: asset(for: clip))
    }

    /// A frame from the end of a saved clip. The recorder already woke the
    /// camera to make the clip, so reading it costs the doorbell nothing.
    /// Fails while the recorder is still writing the clip.
    func lastFrame(of clip: RingRecording) async throws -> CGImage {
        let asset = asset(for: clip)
        let duration = try await asset.load(.duration)
        guard duration.isNumeric, duration.seconds > 0 else { throw RingAPIError.invalidResponse }
        let generator = AVAssetImageGenerator(asset: asset)
        generator.appliesPreferredTrackTransform = true
        generator.maximumSize = CGSize(width: 1280, height: 1280)
        // Any keyframe from the last seconds will do and saves decoding.
        generator.requestedTimeToleranceBefore = CMTime(seconds: 5, preferredTimescale: 600)
        generator.requestedTimeToleranceAfter = .zero
        let end = CMTimeMaximum(.zero, CMTimeSubtract(duration, CMTime(seconds: 1, preferredTimescale: 600)))
        return try await generator.image(at: end).image
    }

    private func asset(for clip: RingRecording) -> AVURLAsset {
        let address = recordingURL(for: clip)
        return AVURLAsset(url: address, options: [
            AVURLAssetHTTPCookiesKey: cookieStorage.cookies(for: address) ?? []
        ])
    }

    private func get<T: Decodable>(_ path: [String]) async throws -> T {
        let bytes = try await data(for: URLRequest(url: url(pathComponents: path)))
        let decoder = JSONDecoder()
        // Python's datetime.isoformat() omits the fractional part on exact seconds.
        decoder.dateDecodingStrategy = .custom { decoder in
            let container = try decoder.singleValueContainer()
            let timestamp = try container.decode(String.self)
            if let date = try? Date.ISO8601FormatStyle(includingFractionalSeconds: true).parse(timestamp) {
                return date
            }
            return try Date.ISO8601FormatStyle().parse(timestamp)
        }
        do { return try decoder.decode(T.self, from: bytes) }
        catch { throw RingAPIError.invalidResponse }
    }

    private func data(for request: URLRequest, isLogin: Bool = false) async throws -> Data {
        try await response(for: request, isLogin: isLogin).0
    }

    private func response(for request: URLRequest, isLogin: Bool = false) async throws -> (Data, HTTPURLResponse) {
        let (bytes, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else { throw RingAPIError.invalidResponse }
        if http.statusCode == 401 && !isLogin { throw RingAPIError.unauthorized }
        guard (200..<300).contains(http.statusCode) else {
            struct Failure: Decodable { let detail: String }
            let detail = try? JSONDecoder().decode(Failure.self, from: bytes).detail
            throw RingAPIError.rejected(status: http.statusCode, detail: detail)
        }
        return (bytes, http)
    }
}

/// Lets cancellation reach a download task that may not have started yet.
private final class ClipDownload: @unchecked Sendable {
    private let lock = NSLock()
    private var task: URLSessionDownloadTask?
    private var observation: NSKeyValueObservation?
    private var cancelled = false

    func start(_ task: URLSessionDownloadTask, progress: @escaping @Sendable (Double) -> Void) {
        lock.lock()
        defer { lock.unlock() }
        self.task = task
        observation = task.progress.observe(\.fractionCompleted) { value, _ in progress(value.fractionCompleted) }
        task.resume()
        if cancelled { task.cancel() }
    }

    func cancel() {
        lock.lock()
        defer { lock.unlock() }
        cancelled = true
        task?.cancel()
    }

    func finished() {
        lock.lock()
        defer { lock.unlock() }
        observation = nil
    }
}

/// A server may redirect a trailing slash on the same origin. Stop before
/// sending a password or a session token to a different origin.
private final class ServerRedirects: NSObject, URLSessionTaskDelegate {
    func urlSession(
        _ session: URLSession, task: URLSessionTask,
        willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
        completionHandler: @escaping @Sendable (URLRequest?) -> Void
    ) {
        if task is URLSessionWebSocketTask {
            completionHandler(nil)
            return
        }
        guard let source = response.url, let next = request.url,
              source.scheme == next.scheme, source.host == next.host, source.port == next.port else {
            completionHandler(nil)
            return
        }
        completionHandler(request)
    }
}
