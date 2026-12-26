import Foundation

/// The page a push opens (`link`, assistantwire.Notification.Link, #19126): an app path the hub checked
/// (`PushLinkOK`), such as `/reviews/2026-W49`. A tap hands `persona://app<path>` to the modules
/// (`Modules.registry.handle`), as a URL the app is opened with; when none claims it, the app opens its own page of that
/// path (`AppModel.openPush`). Pure, for the tests.
nonisolated enum PushLink {
    /// The push's key; optional, older hubs leave it out.
    static let key = "link"

    /// The app path a push names, or nil without one or for anything but an app path.
    static func path(_ info: [AnyHashable: Any]) -> String? {
        (info[key] as? String).flatMap { isAppPath($0) ? $0 : nil }
    }

    /// The URL the modules are offered for a push's link, or nil without one or for anything but an app path.
    static func url(_ info: [AnyHashable: Any]) -> URL? { path(info).flatMap(moduleURL) }

    static func moduleURL(_ path: String) -> URL? { URL(string: "persona://app" + path) }

    /// The page of Persona's an app path is, nil where the app has none (`HubPageLink`): the path after
    /// `persona://open`, as any app link.
    static func page(_ path: String) -> HubPage? {
        URL(string: "persona://open" + path).flatMap { HubPageLink.appPage($0)?.page }
    }

    /// An app path as the web reads it (`validPushLink`, web/src/lib/sw-push.ts): one leading "/", letters, digits and
    /// "/-_.~" only, no empty, "." or ".." segment, 200 bytes at most.
    static func isAppPath(_ path: String) -> Bool {
        guard path.utf8.count >= 2, path.utf8.count <= 200, path.hasPrefix("/"), !path.contains("//") else { return false }
        guard !path.split(separator: "/").contains(where: { $0 == "." || $0 == ".." }) else { return false }
        return path.unicodeScalars.allSatisfy { c in
            ("a"..."z").contains(c) || ("A"..."Z").contains(c) || ("0"..."9").contains(c) || "/-_.~".unicodeScalars.contains(c)
        }
    }
}
