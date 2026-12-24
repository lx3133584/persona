import Foundation

/// Was a message delivered? The hub decides (`GET /api/v1/ops/{id}`, `delivered`), the app shows it: one set of cases with
/// the hub and the web app (spec/fixtures/send-delivery; web/src/lib/send-delivery.ts).
nonisolated enum SendDelivery {
    /// What a message shows as for its receipt.
    enum Shows: String, Equatable, Sendable {
        /// The computer has it.
        case sent
        /// Nothing went in: the conversation's manager keeps it and sends it by itself.
        case kept
        /// The send still runs: no notice yet.
        case waiting
        /// Nobody knows: the notice.
        case inDoubt = "in_doubt"
        /// Nothing went in.
        case failed
    }

    /// When the app asks again by itself (the last gap repeats), and for how long.
    static let recheckSeconds: [TimeInterval] = [2, 4, 8, 15, 30, 60]
    static let recheckFor: TimeInterval = 600

    /// The wait before check `n` (0-based), `elapsed` seconds after the send came in doubt; nil once it is time to stop.
    static func gap(_ n: Int, elapsed: TimeInterval) -> TimeInterval? {
        elapsed >= recheckFor ? nil : recheckSeconds[min(n, recheckSeconds.count - 1)]
    }

    struct Receipt: Decodable, Equatable, Sendable {
        /// The answer the hub recorded for the operation, when it has one.
        struct Result: Decodable, Equatable, Sendable {
            var status: Int?
            var body: Data?

            init(status: Int? = nil, body: Data? = nil) { (self.status, self.body) = (status, body) }
            init(from decoder: Decoder) throws {
                let c = try decoder.container(keyedBy: CodingKeys.self)
                status = try? c.decodeIfPresent(Int.self, forKey: .status)
                body = (try? c.decodeIfPresent(String.self, forKey: .body)).flatMap { Data(base64Encoded: $0) }
            }
            enum CodingKeys: String, CodingKey { case status, body }
        }

        var state: String?
        /// What became of the message, by the hub; absent from an older one, which says only the operation's state and
        /// the answer it recorded.
        var delivered: String?
        /// A queued message is still on its computer, which will put it in or say that it did not.
        var held: Bool?
        var result: Result?

        /// It has not gone in yet: its bubble stays, however long that takes.
        var stays: Bool { delivered == "queued" && held == true }

        var shows: Shows {
            let recorded = result?.body.flatMap { APIError.fields(in: $0)["delivered"] }
            switch delivered ?? (recorded == "yes" || recorded == "none" ? recorded : nil) {
            case "yes", "queued": return .sent // queued: the computer has it, behind the running turn
            case "later": return .kept
            case "none": return .failed
            case "pending": return .waiting
            case .some: return .inDoubt // an answer this version does not know
            case nil: break
            }
            switch state {
            case "done": return .sent
            case "failed": return .failed
            case "pending": return .waiting
            default: return .inDoubt
            }
        }

        /// The refusal the hub recorded, as the request itself would have thrown it.
        var refusal: APIError? {
            guard let status = result?.status, status >= 400, let body = result?.body else { return nil }
            return APIError(status: status, message: APIError.message(in: body) ?? HTTPURLResponse.localizedString(forStatusCode: status),
                            fields: APIError.fields(in: body), rawBody: body)
        }
    }
}
