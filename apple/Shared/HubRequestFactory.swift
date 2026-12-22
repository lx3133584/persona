import Foundation
import PersonaWire

/// Single `URLRequest` construction factory for Hub-bound requests across Apple targets.
///
/// Constructing Hub requests here ensures client protocol admission headers (`X-Persona-Client`,
/// `X-Jarvis-Client`, `X-Persona-Client-Protocol`, `X-Persona-Min-Hub-Protocol`, `X-Persona-App-Build`)
/// are applied atomically at creation time instead of relying on a separate follow-up authorization step.
nonisolated enum HubRequestFactory {
    /// True when `targetURL` points at `hub`'s own origin or at the loopback tunnel currently routing `hub`.
    static func targetsHub(_ targetURL: URL?, hub: URL) -> Bool {
        guard let targetURL else { return false }
        if CloudflareAccess.sameOrigin(targetURL, hub) { return true }
        if let tunnel = HubTransport.via(hub), CloudflareAccess.sameOrigin(targetURL, tunnel) { return true }
        return false
    }

    /// True when `targetURL` carries a non-empty self-authenticating URL signature parameter (such as the Hub's
    /// `?sig=v1...` signed media URLs or pre-signed object-storage URLs), which must keep its own auth and exact query intact.
    static func isSignedURL(_ targetURL: URL?) -> Bool {
        guard let targetURL,
              let items = URLComponents(url: targetURL, resolvingAgainstBaseURL: false)?.queryItems else {
            return false
        }
        return items.contains { item in
            guard let value = item.value, !value.isEmpty else { return false }
            switch item.name.lowercased() {
            case "sig", "x-amz-signature", "x-goog-signature": return true
            default: return false
            }
        }
    }

    /// Applies the device Bearer credential, same-origin Cloudflare Access service token, and explicit
    /// client protocol/surface metadata to `request`.
    static func authorize(
        _ request: inout URLRequest,
        hub: URL,
        token: String,
        access: HubAccess? = nil,
        clientMetadata: RequestClientMetadata = .current
    ) {
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        CloudflareAccess.apply(access, to: &request, hub: hub)
        clientMetadata.apply(to: &request)
    }

    /// Constructs a `URLRequest` and authorizes it atomically whenever `url` targets `hub` (or its active tunnel).
    /// Normal authenticated Hub APIs (`skipAuthIfSigned == false`, the default) always attach Hub credentials even if
    /// query parameters happen to share names like `sig`; only call sites that may load self-signed media/download URLs
    /// opt in with `skipAuthIfSigned: true` so signed URLs (`isSignedURL(url)`) remain unauthenticated with their query intact.
    /// External hosts (`!targetsHub(url, hub: hub)`) never receive Hub credentials or Persona/Jarvis headers.
    static func makeAuthenticated(
        url: URL,
        hub: URL,
        token: String,
        access: HubAccess? = nil,
        cachePolicy: URLRequest.CachePolicy = .useProtocolCachePolicy,
        timeoutInterval: TimeInterval = 60,
        clientMetadata: RequestClientMetadata = .current,
        skipAuthIfSigned: Bool = false
    ) -> URLRequest {
        var request = URLRequest(url: url, cachePolicy: cachePolicy, timeoutInterval: timeoutInterval)
        if targetsHub(url, hub: hub), !(skipAuthIfSigned && isSignedURL(url)) {
            authorize(&request, hub: hub, token: token, access: access, clientMetadata: clientMetadata)
        }
        return request
    }

    /// Constructs a `URLRequest` for an unauthenticated Hub endpoint (such as `/api/v1/health` or
    /// `/api/v1/auth/password/exchange`) with client protocol admission metadata and optional same-origin
    /// Cloudflare Access headers applied at construction time.
    /// When `hub` is provided and `url` does not target `hub` (or its active tunnel), no Hub headers are attached.
    static func makeUnauthenticated(
        url: URL,
        cachePolicy: URLRequest.CachePolicy = .useProtocolCachePolicy,
        timeoutInterval: TimeInterval = 60,
        access: HubAccess? = nil,
        hub: URL? = nil,
        clientMetadata: RequestClientMetadata = .current
    ) -> URLRequest {
        var request = URLRequest(url: url, cachePolicy: cachePolicy, timeoutInterval: timeoutInterval)
        if let hub {
            guard targetsHub(url, hub: hub) else { return request }
            if let access {
                CloudflareAccess.apply(access, to: &request, hub: hub)
            }
        }
        clientMetadata.apply(to: &request)
        return request
    }
}
