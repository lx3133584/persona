import AVFoundation
import CoreMedia
import CoreVideo
import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Captures real `URLRequest`s sent over `URLSession` (bypassing `APIClient.transport`) for `.headers.invalid` hosts
/// and the test loopback tunnel `127.0.0.1:52189`, including real HTTP 302 redirect flows via `wasRedirectedTo`,
/// RFC 9110 byte-range slicing over real playable MP4 bytes, and slow-stream cancellation tracking via `stopLoading()`.
private final class DirectHeadersCaptureProtocol: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var captured: [String: [URLRequest]] = [:]
    nonisolated(unsafe) private static var videoPayload = Data()
    nonisolated(unsafe) private static var slowStarted: [String: Int] = [:]
    nonisolated(unsafe) private static var slowCancelled: [String: Int] = [:]

    private let stateLock = NSLock()
    private var stopped = false
    private var isSlowStream = false
    private var slowBucket = ""
    private var pendingSlowFinish: DispatchWorkItem?

    static let tunnelPort = 52189

    private static func bucket(for url: URL) -> String {
        let host = url.host ?? ""
        if host == "127.0.0.1", let port = url.port {
            return "\(host):\(port)"
        }
        return host
    }

    static func reset(_ bucket: String) {
        lock.withLock {
            captured[bucket] = []
            slowStarted[bucket] = 0
            slowCancelled[bucket] = 0
        }
    }

    static func setVideoPayload(_ data: Data) {
        lock.withLock { videoPayload = data }
    }

    static func requests(to bucket: String) -> [URLRequest] {
        lock.withLock { captured[bucket] ?? [] }
    }

    static func slowStartedCount(for bucket: String) -> Int {
        lock.withLock { slowStarted[bucket] ?? 0 }
    }

    static func slowCancelledCount(for bucket: String) -> Int {
        lock.withLock { slowCancelled[bucket] ?? 0 }
    }

    static func parseByteRange(_ header: String?, total: Int) -> (start: Int, end: Int)? {
        guard total > 0, let header else { return nil }
        let trimmed = header.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.lowercased().hasPrefix("bytes=") else { return nil }
        let spec = trimmed.dropFirst(6).split(separator: ",", maxSplits: 1).first ?? ""
        let parts = spec.split(separator: "-", maxSplits: 1, omittingEmptySubsequences: false)
        guard parts.count == 2, let start = Int(parts[0].trimmingCharacters(in: .whitespaces)), start >= 0 else {
            return nil
        }
        let endStr = parts[1].trimmingCharacters(in: .whitespaces)
        let rawEnd = endStr.isEmpty ? (total - 1) : (Int(endStr) ?? -1)
        guard rawEnd >= start, start < total else { return nil }
        return (start, min(rawEnd, total - 1))
    }

    override class func canInit(with request: URLRequest) -> Bool {
        guard let url = request.url, let host = url.host else { return false }
        return host.hasSuffix(".headers.invalid") || (host == "127.0.0.1" && url.port == tunnelPort)
    }

    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    /// Emulates Foundation/CFNetwork redirect request construction, which copies custom headers onto `newRequest`
    /// before invoking `URLSessionTaskDelegate.urlSession(_:task:willPerformHTTPRedirection:newRequest:completionHandler:)`.
    private func redirectRequest(to target: URL) -> URLRequest {
        var next = URLRequest(url: target)
        next.httpMethod = "GET"
        for (name, value) in request.allHTTPHeaderFields ?? [:] {
            next.setValue(value, forHTTPHeaderField: name)
        }
        return next
    }

    override func startLoading() {
        let url = request.url!
        let key = Self.bucket(for: url)
        Self.lock.withLock { Self.captured[key, default: []].append(request) }

        let comps = URLComponents(url: url, resolvingAgainstBaseURL: false)
        let query: [String: String] = Dictionary(
            (comps?.queryItems ?? []).map { ($0.name, $0.value ?? "") },
            uniquingKeysWith: { _, latest in latest }
        )

        // Same-origin and cross-origin 302 redirect fixtures (real delegate invocation via `wasRedirectedTo`).
        // After `wasRedirectedTo`, CFNetwork follows the delegate's returned request if non-nil, or delivers the
        // 302 response below when the delegate refuses the redirect (`completionHandler(nil)`).
        if let location = redirectLocation(for: url) {
            let redirectResp = HTTPURLResponse(
                url: url,
                statusCode: 302,
                httpVersion: "HTTP/1.1",
                headerFields: ["Location": location.absoluteString]
            )!
            client?.urlProtocol(self, wasRedirectedTo: redirectRequest(to: location), redirectResponse: redirectResp)
            client?.urlProtocol(self, didReceive: redirectResp, cacheStoragePolicy: .notAllowed)
            client?.urlProtocol(self, didLoad: Data())
            client?.urlProtocolDidFinishLoading(self)
            return
        }

        // Real byte-range media serving for AVPlayer + LarkMediaStreamLoader tests.
        if url.path.contains("/lark/media/video") || url.path.hasSuffix("/video.mp4") {
            serveVideo(url: url, bucket: key)
            return
        }

        var status = 200
        var headers = ["Content-Type": "application/json"]
        var body = Data(#"{"ok":true}"#.utf8)

        switch url.path {
        case "/api/v1/lark/raw/documents/header":
            body = Data(#"{"token":"doc_1","type":22,"inMySpace":true,"path":[{"token":"fld_1","name":"Docs"}],"editorName":"Alex"}"#.utf8)
        case "/api/v1/lark/raw/documents/reader/info":
            body = Data(#"{"owner":{"id":"u_1","name":"Alex"},"views":12,"comments":3}"#.utf8)
        case "/api/v1/lark/raw/documents/ai-summary":
            body = Data(#"{"state":"ready","summary":"Brief summary of the fixture document."}"#.utf8)
        case "/api/v1/lark/raw/documents/read":
            let docURL = query["url"] ?? ""
            let format = query["format"] ?? ""
            if format == "markdown", docURL.contains("fallback-json") {
                status = 422
                body = Data(#"{"error":{"code":"DOCUMENT_EXPORT_FORBIDDEN","message":"export disabled"}}"#.utf8)
            } else if format == "markdown" {
                body = Data(##"{"type":"docx","token":"doc_md_1","title":"Design Notes","url":"https://open.feishu.cn/docx/example","authority":{"copy":true,"print":true,"export":true},"markdown":"# Design Notes\n\nHello from Markdown export."}"##.utf8)
            } else if format == "json" {
                body = Data(#"{"title":"Restricted Spec","url":"https://open.feishu.cn/docx/fallback-json","token":"doc_json_1","content":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hello from JSON tree fallback."}]}]},"outline":[{"id":"sec-1","title":"Overview","level":1}],"authority":{"copy":false,"print":false,"export":false}}"#.utf8)
            }
        case "/api/v1/sharing/site":
            body = Data(#"{"origin":"https://share.example.invalid","default_origin":null,"source":"settings","ready":true,"http":false,"can_edit":true}"#.utf8)
        case "/api/v1/agent-shares", "/api/v1/assistant-shares":
            body = Data(#"{"shares":[]}"#.utf8)
        case "/api/v1/personas/custom/avatar/256.png":
            headers = ["Content-Type": "image/png"]
            body = Data([0x89, 0x50, 0x4E, 0x47])
        case let path where path.hasSuffix("/file/download"):
            status = 206
            body = Data([1, 2])
            headers = [
                "Content-Range": "bytes 0-1/10000000",
                "ETag": "\"v1\"",
                "Content-Length": "2",
                "Content-Type": "video/mp4",
            ]
        case let path where path.contains("/lark/media/") || path.hasSuffix("/photo.png"):
            headers = ["Content-Type": "image/png"]
            body = Data([0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A])
        default:
            break
        }

        let response = HTTPURLResponse(url: url, statusCode: status, httpVersion: "HTTP/1.1", headerFields: headers)!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: body)
        client?.urlProtocolDidFinishLoading(self)
    }

    private func serveVideo(url: URL, bucket: String) {
        let payload = Self.lock.withLock { Self.videoPayload }
        let total = payload.count
        let rangeHeader = request.value(forHTTPHeaderField: "Range")

        let status: Int
        var headers: [String: String] = [
            "Content-Type": "video/mp4",
            "Accept-Ranges": "bytes",
        ]
        let slice: Data

        if let rangeHeader {
            guard let parsed = Self.parseByteRange(rangeHeader, total: total) else {
                headers["Content-Range"] = "bytes */\(total)"
                headers["Content-Length"] = "0"
                let resp = HTTPURLResponse(url: url, statusCode: 416, httpVersion: "HTTP/1.1", headerFields: headers)!
                client?.urlProtocol(self, didReceive: resp, cacheStoragePolicy: .notAllowed)
                client?.urlProtocolDidFinishLoading(self)
                return
            }
            status = 206
            slice = payload.subdata(in: parsed.start..<(parsed.end + 1))
            headers["Content-Range"] = "bytes \(parsed.start)-\(parsed.end)/\(total)"
            headers["Content-Length"] = String(slice.count)
        } else {
            status = 200
            slice = payload
            headers["Content-Length"] = String(slice.count)
        }

        let response = HTTPURLResponse(url: url, statusCode: status, httpVersion: "HTTP/1.1", headerFields: headers)!

        // Slow stream fixture: answer the 2-byte contentInformation probe immediately, then hold subsequent data range
        // responses open after delivering the first small chunk so AVPlayer cancellation (`didCancel` / `close()`)
        // visibly triggers `stopLoading()` on the underlying URLSessionDataTask.
        if url.path == "/api/v1/lark/media/video_slow", slice.count > 2 {
            stateLock.withLock {
                isSlowStream = true
                slowBucket = bucket
            }
            Self.lock.withLock { Self.slowStarted[bucket, default: 0] += 1 }
            client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
            let initial = slice.prefix(min(4096, slice.count))
            if !initial.isEmpty {
                client?.urlProtocol(self, didLoad: Data(initial))
            }
            let remaining = slice.dropFirst(initial.count)
            let work = DispatchWorkItem { [weak self] in
                guard let self else { return }
                let alreadyStopped = self.stateLock.withLock { self.stopped }
                guard !alreadyStopped else { return }
                if !remaining.isEmpty {
                    self.client?.urlProtocol(self, didLoad: Data(remaining))
                }
                self.client?.urlProtocolDidFinishLoading(self)
            }
            stateLock.withLock { pendingSlowFinish = work }
            DispatchQueue.global(qos: .utility).asyncAfter(deadline: .now() + .seconds(10), execute: work)
            return
        }

        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        // Deliver larger ranges in 32 KiB chunks to exercise multi-chunk streaming in `LarkMediaStreamLoader`.
        let chunkSize = 32 << 10
        var offset = slice.startIndex
        while offset < slice.endIndex {
            let isStopped = stateLock.withLock { stopped }
            if isStopped { return }
            let next = min(offset + chunkSize, slice.endIndex)
            client?.urlProtocol(self, didLoad: Data(slice[offset..<next]))
            offset = next
        }
        client?.urlProtocolDidFinishLoading(self)
    }

    private func redirectLocation(for url: URL) -> URL? {
        guard let scheme = url.scheme, let host = url.host else { return nil }
        switch url.path {
        case "/api/v1/redirect-same":
            return URL(string: "\(scheme)://\(host)/api/v1/redirect-target")
        case "/api/v1/redirect-cross":
            return URL(string: "https://external-redirect.headers.invalid/target")
        case "/api/v1/lark/raw/documents/redirect-same":
            return URL(string: "\(scheme)://\(host)/api/v1/lark/raw/documents/header")
        case "/api/v1/lark/raw/documents/redirect-cross":
            return URL(string: "https://external-docs-redirect.headers.invalid/header")
        case "/api/v1/lark/media/redirect-same":
            return URL(string: "\(scheme)://\(host)/api/v1/lark/media/video_target")
        case "/api/v1/lark/media/redirect-cross":
            return URL(string: "https://external-av-cdn.headers.invalid/video.mp4")
        default:
            return nil
        }
    }

    override func stopLoading() {
        let (wasSlow, bucket, work) = stateLock.withLock { () -> (Bool, String, DispatchWorkItem?) in
            stopped = true
            let w = pendingSlowFinish
            pendingSlowFinish = nil
            return (isSlowStream, slowBucket, w)
        }
        work?.cancel()
        if wasSlow {
            Self.lock.withLock { Self.slowCancelled[bucket, default: 0] += 1 }
        }
    }
}

/// Synthesizes a deterministic, playable 4-second H.264 MP4 fixture (non-fast-start so `moov` sits at the end of the
/// file, ensuring AVPlayer must issue non-zero byte-range requests both at initial load and on seek).
private nonisolated enum PlayableMP4Fixture {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var cached: Data?

    static func data() async throws -> Data {
        if let existing = lock.withLock({ cached }) {
            return existing
        }
        let generated = try await generate()
        lock.withLock { cached = generated }
        return generated
    }

    private static func generate() async throws -> Data {
        let width = 320
        let height = 240
        let fps: Int32 = 15
        let totalFrames = 60 // 4.0 seconds

        let outputURL = FileManager.default.temporaryDirectory
            .appending(path: "direct-headers-playable-\(UUID().uuidString).mp4")
        defer { try? FileManager.default.removeItem(at: outputURL) }

        let writer = try AVAssetWriter(outputURL: outputURL, fileType: .mp4)
        writer.shouldOptimizeForNetworkUse = false

        let videoSettings: [String: Any] = [
            AVVideoCodecKey: AVVideoCodecType.h264,
            AVVideoWidthKey: width,
            AVVideoHeightKey: height,
            AVVideoCompressionPropertiesKey: [
                AVVideoAverageBitRateKey: 6_500_000,
                AVVideoMaxKeyFrameIntervalKey: Int(fps),
                AVVideoAllowFrameReorderingKey: false,
            ],
        ]
        let input = AVAssetWriterInput(mediaType: .video, outputSettings: videoSettings)
        input.expectsMediaDataInRealTime = false

        let bufferAttributes: [String: Any] = [
            kCVPixelBufferPixelFormatTypeKey as String: kCVPixelFormatType_32BGRA,
            kCVPixelBufferWidthKey as String: width,
            kCVPixelBufferHeightKey as String: height,
        ]
        let adaptor = AVAssetWriterInputPixelBufferAdaptor(
            assetWriterInput: input,
            sourcePixelBufferAttributes: bufferAttributes
        )
        #expect(writer.canAdd(input))
        writer.add(input)

        #expect(writer.startWriting())
        writer.startSession(atSourceTime: .zero)

        let queue = DispatchQueue(label: "persona.test.mp4.fixture")
        nonisolated(unsafe) let writerRef = writer
        nonisolated(unsafe) let inputRef = input
        nonisolated(unsafe) let adaptorRef = adaptor
        nonisolated(unsafe) let cfAttrs = bufferAttributes as CFDictionary
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            var frameIndex = 0
            var completed = false
            inputRef.requestMediaDataWhenReady(on: queue) {
                while !completed && inputRef.isReadyForMoreMediaData {
                    if frameIndex >= totalFrames {
                        completed = true
                        inputRef.markAsFinished()
                        continuation.resume()
                        return
                    }
                    var pixelBuffer: CVPixelBuffer?
                    let status: CVReturn
                    if let pool = adaptorRef.pixelBufferPool {
                        status = CVPixelBufferPoolCreatePixelBuffer(nil, pool, &pixelBuffer)
                    } else {
                        status = CVPixelBufferCreate(
                            nil,
                            width,
                            height,
                            kCVPixelFormatType_32BGRA,
                            cfAttrs,
                            &pixelBuffer
                        )
                    }
                    guard status == kCVReturnSuccess, let buffer = pixelBuffer else {
                        completed = true
                        continuation.resume(throwing: URLError(.cannotCreateFile))
                        return
                    }

                    CVPixelBufferLockBaseAddress(buffer, [])
                    if let base = CVPixelBufferGetBaseAddress(buffer) {
                        let bytesPerRow = CVPixelBufferGetBytesPerRow(buffer)
                        let ptr = base.assumingMemoryBound(to: UInt8.self)
                        // High-entropy deterministic pattern per frame so H.264 emits substantial mdat bytes (~250+ KiB).
                        var seed = UInt32(truncatingIfNeeded: frameIndex &* 2_654_435_761 &+ 1_013_904_223)
                        for y in 0..<height {
                            let row = ptr.advanced(by: y * bytesPerRow)
                            for x in 0..<width {
                                seed = seed &* 1_664_525 &+ 1_013_904_223
                                let px = x * 4
                                row[px] = UInt8(truncatingIfNeeded: seed >> 24)
                                row[px + 1] = UInt8(truncatingIfNeeded: (seed >> 16) ^ UInt32(frameIndex * 7))
                                row[px + 2] = UInt8(truncatingIfNeeded: (seed >> 8) ^ UInt32(y * 3))
                                row[px + 3] = 255
                            }
                        }
                    }
                    CVPixelBufferUnlockBaseAddress(buffer, [])

                    let pts = CMTime(value: CMTimeValue(frameIndex), timescale: fps)
                    guard adaptorRef.append(buffer, withPresentationTime: pts) else {
                        completed = true
                        continuation.resume(throwing: writerRef.error ?? URLError(.cannotWriteToFile))
                        return
                    }
                    frameIndex += 1
                }
            }
        }

        await writer.finishWriting()
        guard writer.status == .completed else {
            throw writer.error ?? URLError(.cannotWriteToFile)
        }
        return try Data(contentsOf: outputURL)
    }
}

/// Regression tests proving every direct Apple Hub request (HTTP, WebSocket, Lark media download, and AV streaming)
/// attaches client protocol admission headers without relying on in-process `APIClient.transport` bypasses, preserves
/// explicit `IntentSupport` surface overrides, keeps signed/external CDN semantics intact, and never leaks Hub
/// credentials or Persona/Jarvis headers on cross-origin requests or HTTP redirects.
@MainActor
@Suite(.serialized)
struct DirectHubProtocolHeadersTests {
    private let access = HubAccess(clientID: "cf-fixture-id", clientSecret: "cf-fixture-secret")!
    private let intentMeta = RequestClientMetadata(platform: .iOS, surface: .intent, version: "2.3.4+56")

    private func makeSession() -> URLSession {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.urlCache = nil
        configuration.httpCookieStorage = nil
        configuration.protocolClasses = [DirectHeadersCaptureProtocol.self]
        return URLSession(configuration: configuration)
    }

    private func makeAPI(
        host: String,
        basePath: String = "",
        access: HubAccess? = nil,
        metadata: RequestClientMetadata = .current,
        session: URLSession? = nil
    ) -> APIClient {
        let config = ServerConfig(url: URL(string: "https://\(host)\(basePath)")!, token: "fixture-token", access: access)
        var api = APIClient(config: config, session: session ?? makeSession())
        api.transport = nil
        api.clientMetadata = metadata
        return api
    }

    private func makeTempMediaDir() throws -> URL {
        let dir = FileManager.default.temporaryDirectory
            .appending(path: "direct-headers-media-\(UUID().uuidString)", directoryHint: .isDirectory)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir
    }

    private func expectProtocolHeaders(
        on request: URLRequest,
        matching metadata: RequestClientMetadata,
        expectedToken: String? = "fixture-token"
    ) {
        if let expectedToken {
            #expect(request.value(forHTTPHeaderField: "Authorization") == "Bearer \(expectedToken)")
        }
        #expect(request.value(forHTTPHeaderField: RequestClientMetadata.headerName) == metadata.value)
        #expect(request.value(forHTTPHeaderField: LegacyNames.clientHeader) == metadata.value)
        #expect(request.value(forHTTPHeaderField: RequestClientMetadata.clientProtocolHeader) == String(metadata.clientProtocol))
        #expect(request.value(forHTTPHeaderField: RequestClientMetadata.minHubProtocolHeader) == String(metadata.minHubProtocol))
        if let build = metadata.appBuild {
            #expect(request.value(forHTTPHeaderField: RequestClientMetadata.appBuildHeader) == String(build))
        }
    }

    private func expectNoHubHeaders(on request: URLRequest) {
        #expect(request.value(forHTTPHeaderField: "Authorization") == nil)
        #expect(request.value(forHTTPHeaderField: CloudflareAccess.idHeader) == nil)
        #expect(request.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == nil)
        #expect(request.value(forHTTPHeaderField: RequestClientMetadata.headerName) == nil)
        #expect(request.value(forHTTPHeaderField: LegacyNames.clientHeader) == nil)
        #expect(request.value(forHTTPHeaderField: RequestClientMetadata.clientProtocolHeader) == nil)
        #expect(request.value(forHTTPHeaderField: RequestClientMetadata.minHubProtocolHeader) == nil)
        #expect(request.value(forHTTPHeaderField: RequestClientMetadata.appBuildHeader) == nil)
        #expect(request.value(forHTTPHeaderField: APIClient.managerHeader) == nil)
        #expect(request.value(forHTTPHeaderField: "X-Client-Request-Id") == nil)
        for name in (request.allHTTPHeaderFields ?? [:]).keys {
            #expect(!CloudflareAccess.isHubHeader(name), "unexpected Hub header \(name) leaked")
        }
    }

    // MARK: 1. Feishu Docs (`FeishuDocsComponents.feishuDocsGet` & `FeishuDocsReaderModel` Markdown + JSON)

    @Test func feishuDocsGetSendsProtocolHeadersWithoutTransportBypass() async throws {
        let host = "feishu-docs.headers.invalid"
        DirectHeadersCaptureProtocol.reset(host)

        let api = makeAPI(host: host, access: access, metadata: intentMeta).manager("m-work")
        let header: FeishuDocsHeader = try await api.feishuDocsGet("documents/header", query: ["url": "https://open.feishu.cn/docx/example"])
        #expect(header.token == "doc_1")
        #expect(header.editorName == "Alex")

        let requests = DirectHeadersCaptureProtocol.requests(to: host)
        #expect(requests.count == 1)
        let req = try #require(requests.first)
        #expect(req.url?.path == "/api/v1/lark/raw/documents/header")
        expectProtocolHeaders(on: req, matching: intentMeta)
        #expect(req.value(forHTTPHeaderField: APIClient.managerHeader) == "m-work")
        #expect(req.value(forHTTPHeaderField: CloudflareAccess.idHeader) == "cf-fixture-id")
        #expect(req.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == "cf-fixture-secret")
    }

    @Test func feishuDocsReaderOpensMarkdownBodyAcrossAllFourEndpointsWithProtocolHeaders() async throws {
        let host = "feishu-reader-md.headers.invalid"
        DirectHeadersCaptureProtocol.reset(host)

        let api = makeAPI(host: host, metadata: intentMeta)
        let model = FeishuDocsReaderModel()
        await model.load(url: "https://open.feishu.cn/docx/example", title: nil, api: api)

        #expect(model.error == nil)
        #expect(model.header?.editorName == "Alex")
        #expect(model.info?.owner?.name == "Alex")
        #expect(model.info?.views == 12)
        #expect(model.summary?.state == "ready")
        #expect(model.summary?.summary == "Brief summary of the fixture document.")
        guard case let .markdown(body, title, copy) = model.content else {
            Issue.record("expected .markdown content, got \(String(describing: model.content)) (error: \(String(describing: model.error)))")
            return
        }
        #expect(title == "Design Notes")
        #expect(copy == true)
        #expect(body.chunks.contains { $0.text.contains("Hello from Markdown export.") })

        let requests = DirectHeadersCaptureProtocol.requests(to: host)
        let expectedPaths: Set<String> = [
            "/api/v1/lark/raw/documents/header",
            "/api/v1/lark/raw/documents/reader/info",
            "/api/v1/lark/raw/documents/ai-summary",
            "/api/v1/lark/raw/documents/read",
        ]
        #expect(requests.count == 4)
        #expect(Set(requests.compactMap { $0.url?.path }) == expectedPaths)
        let readReq = try #require(requests.first { $0.url?.path == "/api/v1/lark/raw/documents/read" })
        #expect(readReq.url?.query?.contains("format=markdown") == true)
        for req in requests {
            expectProtocolHeaders(on: req, matching: intentMeta)
        }
    }

    @Test func feishuDocsReaderFallsBackToJSONTreeAndOpensBodyWithProtocolHeaders() async throws {
        let host = "feishu-reader-json.headers.invalid"
        DirectHeadersCaptureProtocol.reset(host)

        let api = makeAPI(host: host, metadata: intentMeta)
        let model = FeishuDocsReaderModel()
        await model.load(url: "https://open.feishu.cn/docx/fallback-json", title: nil, api: api)

        #expect(model.error == nil)
        guard case let .tree(view) = model.content else {
            Issue.record("expected .tree fallback content, got \(String(describing: model.content)) (error: \(String(describing: model.error)))")
            return
        }
        #expect(view.title == "Restricted Spec")
        #expect(view.content.plainText.contains("Hello from JSON tree fallback."))
        #expect(view.outline.map(\.title) == ["Overview"])
        #expect(view.authority?.copy == false)

        let requests = DirectHeadersCaptureProtocol.requests(to: host)
        let readFormats = requests
            .filter { $0.url?.path == "/api/v1/lark/raw/documents/read" }
            .compactMap { URLComponents(url: $0.url!, resolvingAgainstBaseURL: false)?.queryItems?.first(where: { $0.name == "format" })?.value }
        #expect(readFormats == ["markdown", "json"])
        #expect(requests.count == 5)
        for req in requests {
            expectProtocolHeaders(on: req, matching: intentMeta)
        }
    }

    @Test func feishuDocsReaderDocsOnlyLoadsJSONTreeDirectlyWithProtocolHeaders() async throws {
        let host = "feishu-reader-docsonly.headers.invalid"
        DirectHeadersCaptureProtocol.reset(host)

        let api = makeAPI(host: host, metadata: intentMeta)
        let model = FeishuDocsReaderModel()
        await model.load(url: "https://open.feishu.cn/docx/docs-only", title: nil, api: api, docsOnly: true)

        #expect(model.error == nil)
        guard case let .tree(view) = model.content else {
            Issue.record("expected .tree content in docsOnly mode, got \(String(describing: model.content))")
            return
        }
        #expect(view.title == "Restricted Spec")
        #expect(view.content.plainText.contains("Hello from JSON tree fallback."))

        let requests = DirectHeadersCaptureProtocol.requests(to: host)
        #expect(requests.count == 1)
        let req = try #require(requests.first)
        #expect(req.url?.path == "/api/v1/lark/raw/documents/read")
        #expect(req.url?.query?.contains("format=json") == true)
        expectProtocolHeaders(on: req, matching: intentMeta)
    }

    // MARK: 2. Persona Store (`APIClient.personaFile`)

    @Test func personaFileSendsProtocolHeadersWithoutTransportBypass() async throws {
        let host = "persona-file.headers.invalid"
        DirectHeadersCaptureProtocol.reset(host)

        let api = makeAPI(host: host, access: access, metadata: intentMeta)
        let bytes = try await api.personaFile("custom", "avatar/256.png")
        #expect(bytes == Data([0x89, 0x50, 0x4E, 0x47]))

        let requests = DirectHeadersCaptureProtocol.requests(to: host)
        #expect(requests.count == 1)
        let req = try #require(requests.first)
        #expect(req.url?.path == "/api/v1/personas/custom/avatar/256.png")
        expectProtocolHeaders(on: req, matching: intentMeta)
        #expect(req.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == "cf-fixture-secret")
    }

    // MARK: 3. Agent Sharing (`AgentSharingClient` — site, agent, assistant)

    @Test func agentSharingClientsSendProtocolHeadersWithoutTransportBypass() async throws {
        let host = "agent-sharing.headers.invalid"
        DirectHeadersCaptureProtocol.reset(host)

        let session = makeSession()
        let api = makeAPI(host: host, access: access, metadata: intentMeta, session: session)

        let siteClient = HTTPSharingSiteClient(api: api, session: session)
        let site = try await siteClient.site()
        #expect(site.origin == "https://share.example.invalid")

        let agentClient = HTTPAgentSharingClient(
            api: api,
            manager: "m-work",
            machineID: "example-node",
            sessionID: "session-1",
            scopeValid: { true },
            session: session
        )
        let agentShares = try await agentClient.list()
        #expect(agentShares.shares.isEmpty)

        let assistantClient = HTTPAssistantSharingClient(
            api: api,
            manager: "m-work",
            machineID: "example-node",
            sessionID: "session-2",
            scopeValid: { true },
            session: session
        )
        let assistantShares = try await assistantClient.list()
        #expect(assistantShares.shares.isEmpty)

        let requests = DirectHeadersCaptureProtocol.requests(to: host)
        #expect(requests.count == 3)
        #expect(requests.map { $0.url?.path } == [
            "/api/v1/sharing/site",
            "/api/v1/agent-shares",
            "/api/v1/assistant-shares",
        ])
        for req in requests {
            expectProtocolHeaders(on: req, matching: intentMeta)
            #expect(req.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == "cf-fixture-secret")
        }
        #expect(requests[0].value(forHTTPHeaderField: APIClient.managerHeader) == nil)
        #expect(requests[1].value(forHTTPHeaderField: APIClient.managerHeader) == "m-work")
        #expect(requests[2].value(forHTTPHeaderField: APIClient.managerHeader) == "m-work")
    }

    // MARK: 4. Video File Streaming (`VideoFileSource`)

    @Test func videoFileSourceSendsProtocolHeadersAndPreservesRangeSemantics() async throws {
        let host = "video-range.headers.invalid"
        DirectHeadersCaptureProtocol.reset(host)

        let api = makeAPI(host: host, access: access, metadata: intentMeta)
        let file = FileContent(path: "clip.mp4", name: "clip.mp4", size: 10_000_000, mime: "video/mp4", truncated: true, isDir: false)
        let source = VideoFileSource(api: api, ref: FileRef(machineID: "example-node", path: "clip.mp4", cwd: "/tmp"), file: file)
        defer { source.close() }

        let range = try await source.read(0..<2, "\"v1\"")
        #expect(range.data == Data([1, 2]))

        let requests = DirectHeadersCaptureProtocol.requests(to: host)
        #expect(requests.count == 1)
        let req = try #require(requests.first)
        expectProtocolHeaders(on: req, matching: intentMeta)
        #expect(req.value(forHTTPHeaderField: "Range") == "bytes=0-1")
        #expect(req.value(forHTTPHeaderField: "Accept-Encoding") == "identity")
        #expect(req.value(forHTTPHeaderField: "If-Match") == "\"v1\"")
        #expect(req.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == "cf-fixture-secret")
    }

    // MARK: 5A. Lark Media Byte Fetches (`LarkMedia.data` — Absolute Hub, Tunnel, Signed URL, External CDN)

    @Test func larkMediaDataAuthenticatesUnsignedAbsoluteHubAndTunnelURLsButNotSignedOrExternalCDN() async throws {
        let hubHost = "lark-data.headers.invalid"
        let subPathHost = "lark-subpath.headers.invalid"
        let cdnHost = "cdn-lark.headers.invalid"
        let tunnelBucket = "127.0.0.1:\(DirectHeadersCaptureProtocol.tunnelPort)"
        for key in [hubHost, subPathHost, cdnHost, tunnelBucket] {
            DirectHeadersCaptureProtocol.reset(key)
        }

        let dir = try makeTempMediaDir()
        defer { try? FileManager.default.removeItem(at: dir) }

        let session = makeSession()
        let media = LarkMedia(session: session, directory: dir)
        let api = makeAPI(host: hubHost, access: access, metadata: intentMeta, session: session).manager("m-work")
        let expectedBytes = Data([0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A])

        // 1. Unsigned absolute URL targeting the active Hub: MUST carry Bearer, Cloudflare Access, and protocol headers.
        let absHub = "https://\(hubHost)/api/v1/lark/media/photo_1?ol_account=2"
        #expect(try await media.data(absHub, size: 128, using: api) == expectedBytes)
        let directReq = try #require(DirectHeadersCaptureProtocol.requests(to: hubHost).last)
        #expect(directReq.url?.path == "/api/v1/lark/media/photo_1")
        #expect(directReq.url?.query?.contains("ol_account=2") == true)
        #expect(directReq.url?.query?.contains("size=128") == true)
        expectProtocolHeaders(on: directReq, matching: intentMeta)
        #expect(directReq.value(forHTTPHeaderField: APIClient.managerHeader) == "m-work")
        #expect(directReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == "cf-fixture-id")
        #expect(directReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == "cf-fixture-secret")

        // 2. Unsigned absolute URL targeting a Hub deployed under a base path: strips base path once, carries full headers.
        let subAPI = makeAPI(host: subPathHost, basePath: "/persona", access: access, metadata: intentMeta, session: session)
        let subHubURL = "https://\(subPathHost)/persona/api/v1/lark/media/photo_sub"
        #expect(try await media.data(subHubURL, using: subAPI) == expectedBytes)
        let subReq = try #require(DirectHeadersCaptureProtocol.requests(to: subPathHost).first)
        #expect(subReq.url?.path == "/persona/api/v1/lark/media/photo_sub")
        expectProtocolHeaders(on: subReq, matching: intentMeta)

        // Same origin outside the Hub's `/persona` base path: treated as non-Hub (zero Hub headers).
        let outsideBaseURL = "https://\(subPathHost)/other-app/photo.png"
        #expect(try await media.data(outsideBaseURL, using: subAPI) == expectedBytes)
        let outsideReq = try #require(DirectHeadersCaptureProtocol.requests(to: subPathHost).last)
        #expect(outsideReq.url?.path == "/other-app/photo.png")
        expectNoHubHeaders(on: outsideReq)

        // 3. Unsigned absolute URL targeting the active loopback tunnel: carries Bearer + protocol headers, omits Access.
        let tunnelURL = try #require(URL(string: "http://\(tunnelBucket)"))
        HubTransport.route(api.config.url, via: tunnelURL)
        defer { HubTransport.route(api.config.url, via: nil) }
        let tunneledMedia = "http://\(tunnelBucket)/api/v1/lark/media/photo_tunnel"
        #expect(try await media.data(tunneledMedia, using: api) == expectedBytes)
        let tunnelReq = try #require(DirectHeadersCaptureProtocol.requests(to: tunnelBucket).first)
        #expect(tunnelReq.url?.path == "/api/v1/lark/media/photo_tunnel")
        expectProtocolHeaders(on: tunnelReq, matching: intentMeta)
        #expect(tunnelReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == nil)
        #expect(tunnelReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == nil)
        HubTransport.route(api.config.url, via: nil)

        // 4. Signed absolute Hub URL (`?sig=v1...`): preserves signed URL semantics (no Bearer, no Hub headers, no size mutation).
        let signedURL = "https://\(hubHost)/api/v1/lark/media/photo_signed?sig=v1.claims.mac"
        #expect(try await media.data(signedURL, size: 128, using: api) == expectedBytes)
        let signedReq = try #require(DirectHeadersCaptureProtocol.requests(to: hubHost).last)
        #expect(signedReq.url?.absoluteString == signedURL)
        expectNoHubHeaders(on: signedReq)

        // 5. External third-party CDN URL: must NEVER receive Hub credentials, Cloudflare Access, or protocol headers.
        let externalURL = "https://\(cdnHost)/media/photo.png"
        #expect(try await media.data(externalURL, using: api) == expectedBytes)
        let cdnReq = try #require(DirectHeadersCaptureProtocol.requests(to: cdnHost).first)
        expectNoHubHeaders(on: cdnReq)

        // 6. Same hostname with different port or scheme: NOT the Hub origin, must receive zero Hub headers.
        let wrongPortURL = "https://\(hubHost):8443/api/v1/lark/media/photo_wrong_port"
        let wrongSchemeURL = "http://\(hubHost)/api/v1/lark/media/photo_wrong_scheme"
        #expect(try await media.data(wrongPortURL, using: api) == expectedBytes)
        #expect(try await media.data(wrongSchemeURL, using: api) == expectedBytes)
        let tail = DirectHeadersCaptureProtocol.requests(to: hubHost).suffix(2)
        #expect(tail.count == 2)
        for req in tail {
            expectNoHubHeaders(on: req)
        }
    }

    // MARK: 5B. Lark Media AV Streaming (`AVPlayer` + `LarkMediaStreamLoader` — Real Playback, Non-Zero Range, Redirects & Cancel)

    private func waitUntil(
        timeout: Duration = .seconds(10),
        _ condition: @MainActor () -> Bool
    ) async throws -> Bool {
        let deadline = ContinuousClock.now.advanced(by: timeout)
        while !condition() {
            if ContinuousClock.now >= deadline { return false }
            try await Task.sleep(for: .milliseconds(25))
        }
        return true
    }

    private func rangeLowerBounds(in requests: [URLRequest], total: Int) -> [Int] {
        requests.compactMap { req in
            DirectHeadersCaptureProtocol.parseByteRange(req.value(forHTTPHeaderField: "Range"), total: total)?.start
        }
    }

    /// Drives a real `AVPlayer` over `asset` + `LarkMediaStreamLoader` through initial metadata load (`contentInformation`),
    /// first playback (clock advance >= 0.25s), and a non-zero seek to 2.5s followed by resumed playback (>= 2.75s).
    private func driveRealPlaybackAndSeek(
        asset: AVURLAsset,
        loader: LarkMediaStreamLoader,
        label: String
    ) async throws {
        let item = AVPlayerItem(asset: asset)
        let player = AVPlayer(playerItem: item)
        player.isMuted = true
        player.automaticallyWaitsToMinimizeStalling = false
        defer {
            player.pause()
            player.replaceCurrentItem(with: nil)
            loader.close()
        }

        player.play()
        let becameReady = try await waitUntil(timeout: .seconds(10)) {
            item.status == .readyToPlay || item.status == .failed
        }
        #expect(becameReady, "\(label): timed out waiting for AVPlayerItem readyToPlay")
        #expect(item.status == .readyToPlay, "\(label): AVPlayerItem failed with \(String(describing: item.error))")

        let isPlayable = try await asset.load(.isPlayable)
        let duration = try await asset.load(.duration).seconds
        #expect(isPlayable, "\(label): expected playable AVURLAsset")
        #expect(duration >= 3.0 && duration <= 5.0, "\(label): unexpected duration \(duration)")

        let playedInitially = try await waitUntil(timeout: .seconds(8)) {
            player.currentTime().seconds >= 0.25
        }
        #expect(playedInitially, "\(label): initial playback clock did not advance (currentTime=\(player.currentTime().seconds))")

        // Seek to a non-zero timestamp in the second half of the stream and verify continued playback.
        player.pause()
        let target = 2.5
        let sought = await player.seek(
            to: CMTime(seconds: target, preferredTimescale: 600),
            toleranceBefore: .zero,
            toleranceAfter: .zero
        )
        #expect(sought, "\(label): seek to \(target)s failed")
        #expect(abs(player.currentTime().seconds - target) < 0.3, "\(label): seek landed at \(player.currentTime().seconds)s")

        player.play()
        let resumed = try await waitUntil(timeout: .seconds(8)) {
            player.currentTime().seconds >= target + 0.25
        }
        #expect(resumed, "\(label): playback did not advance after seek (currentTime=\(player.currentTime().seconds))")
    }

    @Test func larkMediaStreamAVPlayerPlaysSeeksRedirectsCancelsAndIsolatesCrossOriginHeaders() async throws {
        let hubHost = "lark-av.headers.invalid"
        let extCDNHost = "external-av-cdn.headers.invalid"
        let tunnelBucket = "127.0.0.1:\(DirectHeadersCaptureProtocol.tunnelPort)"
        for key in [hubHost, extCDNHost, tunnelBucket] {
            DirectHeadersCaptureProtocol.reset(key)
        }

        let mp4 = try await PlayableMP4Fixture.data()
        #expect(mp4.count > (2 << 20), "expected >2 MiB playable MP4 fixture so AVPlayer issues non-zero Range requests, got \(mp4.count) bytes")
        DirectHeadersCaptureProtocol.setVideoPayload(mp4)

        let hub = try #require(URL(string: "https://\(hubHost)"))
        let tunnel = try #require(URL(string: "http://\(tunnelBucket)"))
        let session = makeSession()
        let plainConfig = ServerConfig(url: hub, token: "fixture-token", access: nil)
        let accessConfig = ServerConfig(url: hub, token: "fixture-token", access: access)
        defer { HubTransport.route(hub, via: nil) }

        // 1. Direct unsigned Hub stream (extensionless Hub path): real AVPlayer initial play + non-zero offset seek
        //    drives `resourceLoader(_:shouldWaitForLoadingOfRequestedResource:)`, consumes `contentInformationRequest`,
        //    and sends Bearer + Cloudflare Access + protocol admission headers on every Range request.
        let directURL = LarkMedia.streamURL("/api/v1/lark/media/video_1", hub: hub, manager: "m-work")
        let (directAsset, directLoader) = LarkMedia.makeStreamAsset(
            for: directURL,
            config: accessConfig,
            clientMetadata: intentMeta,
            session: session
        )
        #expect(directAsset.url.scheme == "persona-lark-media")
        let loader1 = try #require(directLoader)
        try await driveRealPlaybackAndSeek(asset: directAsset, loader: loader1, label: "direct-hub")

        let directRequests = DirectHeadersCaptureProtocol.requests(to: hubHost)
        #expect(directRequests.count >= 2, "expected probe + range requests, got \(directRequests.count)")
        let directOffsets = rangeLowerBounds(in: directRequests, total: mp4.count)
        #expect(directOffsets.contains(0), "expected initial 0-offset probe/read, got \(directOffsets)")
        #expect(directOffsets.contains { $0 > 0 }, "expected non-zero byte-range request, got \(directOffsets)")
        for req in directRequests {
            expectProtocolHeaders(on: req, matching: intentMeta)
            #expect(req.value(forHTTPHeaderField: "Accept-Encoding") == "identity")
            #expect(req.value(forHTTPHeaderField: CloudflareAccess.idHeader) == "cf-fixture-id")
            #expect(req.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == "cf-fixture-secret")
        }

        // 2. Tunneled unsigned Hub stream: real AVPlayer playback + seek carries Bearer + protocol headers and omits Access.
        HubTransport.route(hub, via: tunnel)
        let tunneledURL = LarkMedia.streamURL("/api/v1/lark/media/video_tunnel", hub: hub, manager: nil)
        #expect(tunneledURL.host == "127.0.0.1")
        let (tunneledAsset, tunneledLoader) = LarkMedia.makeStreamAsset(
            for: tunneledURL,
            config: accessConfig,
            clientMetadata: intentMeta,
            session: session
        )
        let loader2 = try #require(tunneledLoader)
        try await driveRealPlaybackAndSeek(asset: tunneledAsset, loader: loader2, label: "tunneled-hub")
        HubTransport.route(hub, via: nil)

        let tunnelRequests = DirectHeadersCaptureProtocol.requests(to: tunnelBucket)
        #expect(tunnelRequests.count >= 2)
        let tunnelOffsets = rangeLowerBounds(in: tunnelRequests, total: mp4.count)
        #expect(tunnelOffsets.contains { $0 > 0 }, "expected non-zero offset over tunnel, got \(tunnelOffsets)")
        for req in tunnelRequests {
            expectProtocolHeaders(on: req, matching: intentMeta)
            #expect(req.value(forHTTPHeaderField: CloudflareAccess.idHeader) == nil)
            #expect(req.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == nil)
        }

        // 3. Same-origin 302 redirect on AV stream: real AVPlayer playback + seek retains Bearer & protocol headers on both hops.
        DirectHeadersCaptureProtocol.reset(hubHost)
        let sameRedirectURL = LarkMedia.streamURL("/api/v1/lark/media/redirect-same", hub: hub, manager: nil)
        let (sameAsset, sameLoader) = LarkMedia.makeStreamAsset(
            for: sameRedirectURL,
            config: plainConfig,
            clientMetadata: intentMeta,
            session: session
        )
        let loader3 = try #require(sameLoader)
        try await driveRealPlaybackAndSeek(asset: sameAsset, loader: loader3, label: "same-origin-redirect")

        let sameHops = DirectHeadersCaptureProtocol.requests(to: hubHost)
        #expect(sameHops.contains { $0.url?.path == "/api/v1/lark/media/redirect-same" })
        #expect(sameHops.contains { $0.url?.path == "/api/v1/lark/media/video_target" })
        let sameTargetHops = sameHops.filter { $0.url?.path == "/api/v1/lark/media/video_target" }
        #expect(rangeLowerBounds(in: sameTargetHops, total: mp4.count).contains { $0 > 0 })
        for hop in sameHops {
            expectProtocolHeaders(on: hop, matching: intentMeta)
        }

        // 4. Cross-origin 302 redirect on AV stream (without Access): real AVPlayer plays + seeks through redirect,
        //    while Hub hops carry full protocol headers and EVERY external CDN hop strips Authorization & Persona/Jarvis headers.
        DirectHeadersCaptureProtocol.reset(hubHost)
        DirectHeadersCaptureProtocol.reset(extCDNHost)
        let crossRedirectURL = LarkMedia.streamURL("/api/v1/lark/media/redirect-cross", hub: hub, manager: nil)
        let (crossAsset, crossLoader) = LarkMedia.makeStreamAsset(
            for: crossRedirectURL,
            config: plainConfig,
            clientMetadata: intentMeta,
            session: session
        )
        let loader4 = try #require(crossLoader)
        try await driveRealPlaybackAndSeek(asset: crossAsset, loader: loader4, label: "cross-origin-redirect")

        let crossHubHops = DirectHeadersCaptureProtocol.requests(to: hubHost)
        let crossCDNHops = DirectHeadersCaptureProtocol.requests(to: extCDNHost)
        #expect(crossHubHops.count >= 2)
        #expect(crossCDNHops.count >= 2)
        #expect(rangeLowerBounds(in: crossCDNHops, total: mp4.count).contains(0))
        #expect(rangeLowerBounds(in: crossCDNHops, total: mp4.count).contains { $0 > 0 })
        for hop in crossHubHops {
            expectProtocolHeaders(on: hop, matching: intentMeta)
        }
        for hop in crossCDNHops {
            expectNoHubHeaders(on: hop)
            #expect(hop.value(forHTTPHeaderField: "Range") != nil)
        }

        // 5. Cross-origin 302 redirect on AV stream (with Cloudflare Access): real AVPlayer item fails because HubRedirects
        //    refuses the cross-origin redirect immediately and the external CDN receives 0 requests.
        DirectHeadersCaptureProtocol.reset(hubHost)
        DirectHeadersCaptureProtocol.reset(extCDNHost)
        let (blockedAsset, blockedLoader) = LarkMedia.makeStreamAsset(
            for: crossRedirectURL,
            config: accessConfig,
            clientMetadata: intentMeta,
            session: session
        )
        let loader5 = try #require(blockedLoader)
        let blockedItem = AVPlayerItem(asset: blockedAsset)
        let blockedPlayer = AVPlayer(playerItem: blockedItem)
        blockedPlayer.isMuted = true
        blockedPlayer.play()
        let blockedFailed = try await waitUntil(timeout: .seconds(6)) {
            blockedItem.status == .failed
        }
        blockedPlayer.pause()
        blockedPlayer.replaceCurrentItem(with: nil)
        loader5.close()
        #expect(blockedFailed, "expected AVPlayerItem to fail on Cloudflare Access cross-origin redirect")
        #expect(!DirectHeadersCaptureProtocol.requests(to: hubHost).isEmpty)
        #expect(DirectHeadersCaptureProtocol.requests(to: extCDNHost).isEmpty)

        // 6. Cancellation (`didCancel` + `close()`): unloading an in-flight AVPlayerItem on a slow stream cancels the
        //    underlying URLSessionDataTask (`stopLoading()`), and closing prevents any subsequent network requests.
        DirectHeadersCaptureProtocol.reset(hubHost)
        let slowURL = LarkMedia.streamURL("/api/v1/lark/media/video_slow", hub: hub, manager: nil)
        let (slowAsset, slowLoader) = LarkMedia.makeStreamAsset(
            for: slowURL,
            config: plainConfig,
            clientMetadata: intentMeta,
            session: session
        )
        let loader6 = try #require(slowLoader)
        let slowItem = AVPlayerItem(asset: slowAsset)
        let slowPlayer = AVPlayer(playerItem: slowItem)
        slowPlayer.isMuted = true
        slowPlayer.play()
        let slowStarted = try await waitUntil(timeout: .seconds(6)) {
            DirectHeadersCaptureProtocol.slowStartedCount(for: hubHost) >= 1
        }
        #expect(slowStarted, "expected AVPlayer to enter in-flight data range request on slow stream")

        // Detach item first so CoreMedia drives `resourceLoader(_:didCancel:)` before `loader.close()`.
        slowPlayer.pause()
        slowPlayer.replaceCurrentItem(with: nil)
        slowAsset.cancelLoading()
        let cancelledViaLoader = try await waitUntil(timeout: .seconds(5)) {
            DirectHeadersCaptureProtocol.slowCancelledCount(for: hubHost) >= 1
        }
        loader6.close()
        #expect(cancelledViaLoader, "expected in-flight range request to be cancelled via resourceLoader didCancel/stopLoading")
        let countAfterClose = DirectHeadersCaptureProtocol.requests(to: hubHost).count
        try await Task.sleep(for: .milliseconds(250))
        #expect(DirectHeadersCaptureProtocol.requests(to: hubHost).count == countAfterClose, "expected zero requests after loader.close()")

        // 7. External CDN, signed Hub URL, wrong port, and wrong scheme: bare AVURLAsset without loader or Hub headers.
        let cdnURL = LarkMedia.streamURL("https://\(extCDNHost)/video.mp4", hub: hub, manager: "m-work")
        let signedURL = try #require(URL(string: "https://\(hubHost)/api/v1/lark/media/video_1?sig=v1.claims.mac"))
        let wrongPort = try #require(URL(string: "https://\(hubHost):8443/api/v1/lark/media/video_1"))
        let wrongScheme = try #require(URL(string: "http://\(hubHost)/api/v1/lark/media/video_1"))
        for unauthed in [cdnURL, signedURL, wrongPort, wrongScheme] {
            let (asset, loader) = LarkMedia.makeStreamAsset(for: unauthed, config: accessConfig, clientMetadata: intentMeta, session: session)
            #expect(loader == nil, "expected bare asset without Hub loader for \(unauthed)")
            #expect(asset.url == unauthed)
        }
    }

    // MARK: 6. Same-Origin & Cross-Origin HTTP Redirect Header Isolation (`CloudflareAccess.follow` & `HubRedirects`)

    @Test func hubRedirectsRetainHeadersSameOriginAndStripAllHubHeadersCrossOrigin() async throws {
        let hubHost = "redirect-hub.headers.invalid"
        let extHost = "external-redirect.headers.invalid"
        let extDocsHost = "external-docs-redirect.headers.invalid"
        for key in [hubHost, extHost, extDocsHost] {
            DirectHeadersCaptureProtocol.reset(key)
        }

        // Direct policy verification on CloudflareAccess.follow & HubRedirects.shared.
        let hubURL = try #require(URL(string: "https://\(hubHost)/api/v1/redirect-cross"))
        var original = URLRequest(url: hubURL)
        ServerConfig(url: try #require(URL(string: "https://\(hubHost)")), token: "fixture-token").authorize(&original, clientMetadata: intentMeta)
        original.setValue("m-work", forHTTPHeaderField: APIClient.managerHeader)
        original.setValue("op-123", forHTTPHeaderField: LegacyNames.operationIDHeader)
        original.setValue("req-123", forHTTPHeaderField: "X-Client-Request-Id")
        original.setValue("application/json", forHTTPHeaderField: "Accept")

        // Same-origin redirect keeps all headers.
        var sameNext = original
        sameNext.url = URL(string: "https://\(hubHost)/api/v1/redirect-target")
        let followedSame = try #require(CloudflareAccess.follow(sameNext, from: original, responseURL: hubURL))
        expectProtocolHeaders(on: followedSame, matching: intentMeta)
        #expect(followedSame.value(forHTTPHeaderField: APIClient.managerHeader) == "m-work")
        #expect(followedSame.value(forHTTPHeaderField: LegacyNames.operationIDHeader) == "op-123")

        // Cross-origin redirect without Access strips every Hub/Persona/Jarvis/Auth header and keeps benign ones.
        var crossNext = original
        crossNext.url = URL(string: "https://\(extHost)/target")
        let followedCross = try #require(CloudflareAccess.follow(crossNext, from: original, responseURL: hubURL))
        expectNoHubHeaders(on: followedCross)
        #expect(followedCross.value(forHTTPHeaderField: "Accept") == "application/json")

        // Multi-hop bounce back to original origin (`Hub -> External -> Hub`) still strips because `responseURL` is off-origin.
        var bounceBack = original
        bounceBack.url = URL(string: "https://\(hubHost)/api/v1/after-bounce")
        let externalResponseURL = try #require(URL(string: "https://\(extHost)/bounce"))
        let followedBounce = try #require(CloudflareAccess.follow(bounceBack, from: original, responseURL: externalResponseURL))
        expectNoHubHeaders(on: followedBounce)

        // End-to-end APIClient.request: same-origin redirect retains headers.
        let plainAPI = makeAPI(host: hubHost, access: nil, metadata: intentMeta).manager("m-work")
        _ = try await plainAPI.request("GET", "/api/v1/redirect-same")
        let sameRequests = DirectHeadersCaptureProtocol.requests(to: hubHost)
        #expect(sameRequests.map { $0.url?.path } == ["/api/v1/redirect-same", "/api/v1/redirect-target"])
        for req in sameRequests {
            expectProtocolHeaders(on: req, matching: intentMeta)
            #expect(req.value(forHTTPHeaderField: APIClient.managerHeader) == "m-work")
        }

        // End-to-end APIClient.request: cross-origin redirect without Access strips all Hub headers on second hop.
        DirectHeadersCaptureProtocol.reset(hubHost)
        DirectHeadersCaptureProtocol.reset(extHost)
        _ = try await plainAPI.request("GET", "/api/v1/redirect-cross")
        let firstHop = try #require(DirectHeadersCaptureProtocol.requests(to: hubHost).first)
        expectProtocolHeaders(on: firstHop, matching: intentMeta)
        let secondHop = try #require(DirectHeadersCaptureProtocol.requests(to: extHost).first)
        expectNoHubHeaders(on: secondHop)

        // End-to-end FeishuDocsComponents.feishuDocsGet: same-origin retains headers, cross-origin strips all Hub headers.
        DirectHeadersCaptureProtocol.reset(hubHost)
        let docHeader: FeishuDocsHeader = try await plainAPI.feishuDocsGet("documents/redirect-same")
        #expect(docHeader.token == "doc_1")
        let docSameHops = DirectHeadersCaptureProtocol.requests(to: hubHost)
        #expect(docSameHops.map { $0.url?.path } == ["/api/v1/lark/raw/documents/redirect-same", "/api/v1/lark/raw/documents/header"])
        for hop in docSameHops {
            expectProtocolHeaders(on: hop, matching: intentMeta)
            #expect(hop.value(forHTTPHeaderField: APIClient.managerHeader) == "m-work")
        }

        DirectHeadersCaptureProtocol.reset(hubHost)
        DirectHeadersCaptureProtocol.reset(extDocsHost)
        struct OKAnswer: Decodable { var ok: Bool }
        let crossDoc: OKAnswer = try await plainAPI.feishuDocsGet("documents/redirect-cross")
        #expect(crossDoc.ok)
        let docFirstHop = try #require(DirectHeadersCaptureProtocol.requests(to: hubHost).first)
        expectProtocolHeaders(on: docFirstHop, matching: intentMeta)
        let docExtHop = try #require(DirectHeadersCaptureProtocol.requests(to: extDocsHost).first)
        expectNoHubHeaders(on: docExtHop)

        // End-to-end APIClient.request with Cloudflare Access: cross-origin redirect is blocked completely (302 returned, 0 external requests).
        DirectHeadersCaptureProtocol.reset(extHost)
        let accessAPI = makeAPI(host: hubHost, access: access, metadata: intentMeta)
        do {
            _ = try await accessAPI.request("GET", "/api/v1/redirect-cross")
            Issue.record("expected cross-origin redirect with Cloudflare Access to fail with 302 APIError")
        } catch let error as APIError {
            #expect(error.status == 302)
        }
        #expect(DirectHeadersCaptureProtocol.requests(to: extHost).isEmpty)
    }

    // MARK: 7–12. Direct WebSocket Upgrade Requests

    @Test func webSocketEndpointsDeclareProtocolHeadersAndPreserveExplicitClientMetadata() throws {
        let host = "ws-endpoints.headers.invalid"
        let config = ServerConfig(url: try #require(URL(string: "https://\(host)")), token: "fixture-token", access: access)
        var api = APIClient(config: config).manager("m-voice")
        api.extensionsAPI = true
        api.clientMetadata = intentMeta

        // #6 PortForwarder (default .current and explicit override)
        let pfDefault = PortForwarder.connectRequest(.init(group: "", machine: "node-1", port: 3000), config: config)
        expectProtocolHeaders(on: pfDefault, matching: .current)
        let pfIntent = PortForwarder.connectRequest(.init(group: "", machine: "node-1", port: 3000), config: config, clientMetadata: intentMeta)
        expectProtocolHeaders(on: pfIntent, matching: intentMeta)

        // #7 PreviewStreamLogic (default .current and explicit override)
        let viewport = PreviewViewport(width: 390, height: 844, dpr: 3, mobile: true)
        let previewDefault = PreviewStreamLogic.connectRequest(machine: "node-1", port: 5173, path: "/", viewport: viewport, config: config)
        expectProtocolHeaders(on: previewDefault, matching: .current)
        let previewIntent = PreviewStreamLogic.connectRequest(
            machine: "node-1",
            port: 5173,
            path: "/",
            viewport: viewport,
            config: config,
            clientMetadata: intentMeta
        )
        expectProtocolHeaders(on: previewIntent, matching: intentMeta)

        // #8 MeetingAudioEndpoint (preserves Wi-Fi constraint and api.clientMetadata)
        let meeting = MeetingAudioEndpoint.request(api, recording: UUID(), wifiOnly: true)
        expectProtocolHeaders(on: meeting, matching: intentMeta)
        #expect(meeting.allowsCellularAccess == false)

        // #9 HubDictationEndpoint (preserves manager routing and api.clientMetadata)
        let dictation = HubDictationEndpoint.request(api)
        expectProtocolHeaders(on: dictation, matching: intentMeta)
        #expect(dictation.value(forHTTPHeaderField: APIClient.managerHeader) == "m-voice")

        // #10 VoiceEndpoint (preserves manager routing and api.clientMetadata)
        let voice = VoiceEndpoint.request(api, extensionID: "voice")
        expectProtocolHeaders(on: voice, matching: intentMeta)
        #expect(voice.value(forHTTPHeaderField: APIClient.managerHeader) == "m-voice")

        // #11 VoiceAvatarEndpoint (preserves call token query, manager routing, and api.clientMetadata)
        let avatar = VoiceAvatarEndpoint.request(api, extensionID: "voice", token: "call-tok-1")
        expectProtocolHeaders(on: avatar, matching: intentMeta)
        #expect(avatar.url?.query?.contains("call=call-tok-1") == true)
        #expect(avatar.value(forHTTPHeaderField: APIClient.managerHeader) == "m-voice")
    }

    // MARK: Shared Entrypoint, Single Factory & Unauthenticated Hub Exchange

    @Test func hubRequestFactoryAttachesProtocolHeadersPreservesMetadataAndRespectsTargetAndSignatureGuards() async throws {
        let host = "factory.headers.invalid"
        let hub = try #require(URL(string: "https://\(host)/sub"))
        let config = ServerConfig(url: hub, token: "fixture-token", access: access)
        let customMeta = RequestClientMetadata(
            platform: .iOS,
            surface: .intent,
            version: "9.9.9+4321",
            clientProtocol: 2,
            minHubProtocol: 1
        )

        // 1. ServerConfig.makeRequest: default .current, cachePolicy, timeoutInterval, same-origin CF Access, all 3 protocol headers.
        let hubURL = hub.appending(path: "api/v1/items")
        let defaultReq = config.makeRequest(
            url: hubURL,
            cachePolicy: .reloadIgnoringLocalCacheData,
            timeoutInterval: 25
        )
        #expect(defaultReq.url == hubURL)
        #expect(defaultReq.cachePolicy == .reloadIgnoringLocalCacheData)
        #expect(defaultReq.timeoutInterval == 25)
        #expect(defaultReq.value(forHTTPHeaderField: RequestClientMetadata.headerName) == RequestClientMetadata.current.value)
        #expect(defaultReq.value(forHTTPHeaderField: RequestClientMetadata.clientProtocolHeader) == String(RequestClientMetadata.current.clientProtocol))
        #expect(defaultReq.value(forHTTPHeaderField: RequestClientMetadata.minHubProtocolHeader) == String(RequestClientMetadata.current.minHubProtocol))
        expectProtocolHeaders(on: defaultReq, matching: .current)
        #expect(defaultReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == access.clientID)
        #expect(defaultReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == access.clientSecret)

        // 2. ServerConfig.makeRequest with explicit clientMetadata (preserves .intent and custom version/build).
        let explicitReq = config.makeRequest(
            url: hubURL,
            cachePolicy: .returnCacheDataDontLoad,
            timeoutInterval: 12,
            clientMetadata: customMeta
        )
        #expect(explicitReq.cachePolicy == .returnCacheDataDontLoad)
        #expect(explicitReq.timeoutInterval == 12)
        #expect(explicitReq.value(forHTTPHeaderField: RequestClientMetadata.headerName) == customMeta.value)
        #expect(explicitReq.value(forHTTPHeaderField: RequestClientMetadata.clientProtocolHeader) == "2")
        #expect(explicitReq.value(forHTTPHeaderField: RequestClientMetadata.minHubProtocolHeader) == "1")
        #expect(explicitReq.value(forHTTPHeaderField: RequestClientMetadata.appBuildHeader) == "4321")
        expectProtocolHeaders(on: explicitReq, matching: customMeta)
        #expect(explicitReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == access.clientID)
        #expect(explicitReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == access.clientSecret)

        // 3. APIClient.makeRequest preserves api.clientMetadata without dropping to .current.
        var api = APIClient(config: config)
        api.clientMetadata = customMeta
        let apiReq = api.makeRequest(
            url: api.url("/api/v1/lark/raw/documents/read", query: ["url": "https://open.feishu.cn/docx/1"]),
            cachePolicy: .reloadIgnoringLocalCacheData,
            timeoutInterval: 45
        )
        #expect(apiReq.cachePolicy == .reloadIgnoringLocalCacheData)
        #expect(apiReq.timeoutInterval == 45)
        expectProtocolHeaders(on: apiReq, matching: customMeta)
        #expect(apiReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == access.clientID)
        #expect(apiReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == access.clientSecret)

        // 4. WebSocket scheme (wss://) on the hub origin is recognized by targetsHub and authorized.
        let wsURL = try #require(URL(string: "wss://\(host)/sub/api/v1/ws"))
        let wsReq = config.makeRequest(url: wsURL, timeoutInterval: 15, clientMetadata: customMeta)
        expectProtocolHeaders(on: wsReq, matching: customMeta)
        #expect(wsReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == access.clientID)
        #expect(wsReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == access.clientSecret)

        // 5. Active loopback tunnel targeting this hub is recognized by targetsHub and omits CF Access headers.
        let tunnel = try #require(URL(string: "http://127.0.0.1:\(DirectHeadersCaptureProtocol.tunnelPort)"))
        HubTransport.route(hub, via: tunnel)
        defer { HubTransport.route(hub, via: nil) }
        let tunneledURL = tunnel.appending(path: "sub/api/v1/items")
        let tunneledReq = config.makeRequest(url: tunneledURL, timeoutInterval: 18, clientMetadata: customMeta)
        #expect(tunneledReq.timeoutInterval == 18)
        expectProtocolHeaders(on: tunneledReq, matching: customMeta)
        #expect(tunneledReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == nil)
        #expect(tunneledReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == nil)

        // 6. External host (!targetsHub) receives no Authorization, CF Access, or Persona/Jarvis headers.
        let externalURL = try #require(URL(string: "https://cdn.headers.invalid/media/file.png"))
        let externalReq = config.makeRequest(
            url: externalURL,
            cachePolicy: .reloadIgnoringLocalCacheData,
            timeoutInterval: 20,
            clientMetadata: customMeta
        )
        #expect(externalReq.cachePolicy == .reloadIgnoringLocalCacheData)
        #expect(externalReq.timeoutInterval == 20)
        expectNoHubHeaders(on: externalReq)

        // 7. Normal authenticated Hub APIs carrying `sig` / signature-named query parameters (including valueless `?sig`)
        //    must keep Bearer + Cloudflare Access + protocol headers, verified via both factory and real URLProtocol capture.
        let emptySigURL = try #require(URL(string: "https://\(host)/sub/api/v1/items?sig"))
        #expect(ServerConfig.isSignedURL(emptySigURL) == false)
        for normalWithSig in [
            "https://\(host)/sub/api/v1/items?sig=v1abc",
            "https://\(host)/sub/api/v1/items?sig",
            "https://\(host)/sub/api/v1/items?X-Amz-Signature=literal",
        ] {
            let targetURL = try #require(URL(string: normalWithSig))
            let normalReq = config.makeRequest(url: targetURL, clientMetadata: customMeta)
            expectProtocolHeaders(on: normalReq, matching: customMeta)
            #expect(normalReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == access.clientID)
            #expect(normalReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == access.clientSecret)
        }

        let liveHost = "factory-sig.headers.invalid"
        DirectHeadersCaptureProtocol.reset(liveHost)
        let liveSession = makeSession()
        let liveAPI = makeAPI(host: liveHost, access: access, metadata: customMeta, session: liveSession)
        _ = try await liveAPI.request("GET", "/api/v1/items", query: ["sig": "v1abc"])
        _ = try await liveAPI.request("GET", "/api/v1/items", repeated: [URLQueryItem(name: "sig", value: nil)])
        let _: FeishuDocsHeader = try await liveAPI.feishuDocsGet("documents/header", query: ["sig": "v1abc"])
        let liveCaptured = DirectHeadersCaptureProtocol.requests(to: liveHost)
        #expect(liveCaptured.count == 3)
        for req in liveCaptured {
            expectProtocolHeaders(on: req, matching: customMeta)
            #expect(req.value(forHTTPHeaderField: CloudflareAccess.idHeader) == access.clientID)
            #expect(req.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == access.clientSecret)
        }

        // 7B. Real pre-signed media/download URLs explicitly skip Bearer, Cloudflare Access, and protocol headers.
        DirectHeadersCaptureProtocol.reset(liveHost)
        let tempDir = try makeTempMediaDir()
        defer { try? FileManager.default.removeItem(at: tempDir) }
        let media = LarkMedia(session: liveSession, directory: tempDir)
        let signedMediaString = "https://\(liveHost)/api/v1/lark/media/photo.png?sig=v1abc"
        _ = try await media.data(signedMediaString, using: liveAPI)
        let signedCaptured = DirectHeadersCaptureProtocol.requests(to: liveHost)
        #expect(signedCaptured.count == 1)
        expectNoHubHeaders(on: try #require(signedCaptured.first))

        for signed in [
            "https://\(host)/sub/api/v1/lark/media/1?sig=v1abc",
            "https://\(host)/sub/api/v1/media/2?X-Amz-Signature=deadbeef",
            "https://\(host)/sub/api/v1/media/3?X-Goog-Signature=cafebabe",
        ] {
            let signedURL = try #require(URL(string: signed))
            #expect(ServerConfig.isSignedURL(signedURL))
            let streamResult = LarkMedia.makeStreamAsset(for: signedURL, config: config, clientMetadata: customMeta)
            #expect(streamResult.loader == nil)
            let loader = LarkMediaStreamLoader(sourceURL: signedURL, config: config, clientMetadata: customMeta)
            expectNoHubHeaders(on: loader.makeRequest(rangeHeader: nil))
        }

        // 8. Unauthenticated factory endpoint:
        //    - Same-hub target attaches protocol headers + same-origin CF Access but no Bearer token.
        //    - Unpaired probe / login call (hub == nil) attaches protocol headers without Bearer token.
        //    - Known hub + cross-origin external target leaks zero Bearer, CF Access, or Persona/Jarvis protocol headers.
        let healthURL = hub.appending(path: "api/v1/health")
        let unauthReq = HubRequestFactory.makeUnauthenticated(
            url: healthURL,
            cachePolicy: .reloadIgnoringLocalCacheData,
            timeoutInterval: 3,
            access: access,
            hub: hub,
            clientMetadata: customMeta
        )
        #expect(unauthReq.cachePolicy == .reloadIgnoringLocalCacheData)
        #expect(unauthReq.timeoutInterval == 3)
        #expect(unauthReq.value(forHTTPHeaderField: "Authorization") == nil)
        #expect(unauthReq.value(forHTTPHeaderField: RequestClientMetadata.headerName) == customMeta.value)
        #expect(unauthReq.value(forHTTPHeaderField: RequestClientMetadata.clientProtocolHeader) == "2")
        #expect(unauthReq.value(forHTTPHeaderField: RequestClientMetadata.minHubProtocolHeader) == "1")
        expectProtocolHeaders(on: unauthReq, matching: customMeta, expectedToken: nil)
        #expect(unauthReq.value(forHTTPHeaderField: CloudflareAccess.idHeader) == access.clientID)
        #expect(unauthReq.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == access.clientSecret)

        let unpairedProbe = HubRequestFactory.makeUnauthenticated(
            url: healthURL,
            timeoutInterval: 10,
            clientMetadata: customMeta
        )
        #expect(unpairedProbe.timeoutInterval == 10)
        #expect(unpairedProbe.value(forHTTPHeaderField: "Authorization") == nil)
        #expect(unpairedProbe.value(forHTTPHeaderField: CloudflareAccess.idHeader) == nil)
        #expect(unpairedProbe.value(forHTTPHeaderField: CloudflareAccess.secretHeader) == nil)
        expectProtocolHeaders(on: unpairedProbe, matching: customMeta, expectedToken: nil)

        let unauthExternal = HubRequestFactory.makeUnauthenticated(
            url: externalURL,
            access: access,
            hub: hub,
            clientMetadata: customMeta
        )
        expectNoHubHeaders(on: unauthExternal)
    }

    @Test func serverConfigAuthorizeAndPasswordExchangeAttachProtocolHeaders() throws {
        let hub = try #require(URL(string: "https://auth-entry.headers.invalid"))
        let config = ServerConfig(url: hub, token: "fixture-token", access: access)

        var defaultReq = URLRequest(url: hub.appending(path: "api/v1/ok"))
        config.authorize(&defaultReq)
        expectProtocolHeaders(on: defaultReq, matching: .current)

        var intentReq = URLRequest(url: hub.appending(path: "api/v1/ok"))
        intentReq.setValue("bytes=0-10", forHTTPHeaderField: "Range")
        config.authorize(&intentReq, clientMetadata: intentMeta)
        expectProtocolHeaders(on: intentReq, matching: intentMeta)
        #expect(intentReq.value(forHTTPHeaderField: "Range") == "bytes=0-10")

        let login = try PasswordLoginRequest(address: "https://auth-entry.headers.invalid", name: "iPhone", kind: "ios")
        let exchangeReq = try login.exchangeRequest(code: String(repeating: "a", count: 43))
        expectProtocolHeaders(on: exchangeReq, matching: .current, expectedToken: nil)
        #expect(exchangeReq.value(forHTTPHeaderField: "Authorization") == nil)
    }
}
