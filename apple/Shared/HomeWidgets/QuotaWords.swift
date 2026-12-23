import Foundation

/// The Quota Board widget's words. Each has room for about nine Latin or five Chinese characters.
nonisolated enum QuotaWords {
    static var weekLeft: String { interfaceText("Week left [Quota Board]") } // perf-ok: drawn once per timeline entry, in the widget extension
    /// What is known of the week, where the number itself has no place: "Wk 60%", "Old 60%", "Wk no data".
    static func week(_ face: QuotaFace) -> String {
        guard let percent = face.percent else { return interfaceText("Week no data [Quota Board]") } // perf-ok: drawn once per timeline entry, in the widget extension
        let left = "\(percent)%"
        return face.isOld ? interfaceText("Old week \(left) [Quota Board]") : interfaceText("Week \(left) [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
    }
    static var old: String { interfaceText("Old [Quota Board]") } // perf-ok: drawn once per timeline entry, in the widget extension

    /// What has stopped a frozen account; when it is back has a line of its own.
    static func stopped(_ face: QuotaFace) -> String { face.isLineOld ? old + " " + tag(face) : reason(face) }
    private static func reason(_ face: QuotaFace) -> String {
        face.blocked ? interfaceText("5h used up [Quota Board]") : paused // perf-ok: drawn once per timeline entry, in the widget extension
    }
    /// Where the words for what stopped the account have no room for it: "Old 21:37", when that was read.
    static func stoppedSince(_ face: QuotaFace, at now: Date) -> String? {
        guard face.frozen, face.isLineOld else { return nil }
        return face.lineReadAt.map { old + " " + since($0, at: now) } ?? old
    }
    /// The same on a tube, or beside "Old": shorter.
    static func tag(_ face: QuotaFace) -> String {
        face.blocked ? interfaceText("5h off [Quota Board]") : paused // perf-ok: drawn once per timeline entry, in the widget extension
    }
    private static var paused: String { interfaceText("Cooling [Quota Board]") } // perf-ok: drawn once per timeline entry, in the widget extension

    /// The line under one account's number. A frozen account's says only when it is back: "Old" has a place of its own there.
    static func line(_ face: QuotaFace, at now: Date) -> String {
        let words = line(face.line, at: now) ?? reason(face)
        return !face.frozen && (face.isLineOld || (face.isOld && !face.hasOldTag)) ? old + " " + words : words
    }

    /// When a frozen account is back, if anyone said.
    static func back(_ face: QuotaFace, at now: Date) -> String? { line(face.line, at: now) }

    private static func line(_ line: QuotaFace.Line, at now: Date) -> String? {
        switch line {
        case .weekBack(let date): date.map { interfaceText("Back on \(day($0)) [Quota Board]") } ?? interfaceText("Used up [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
        case .weekResets(let date): date.map { interfaceText("Resets on \(day($0)) [Quota Board]") } ?? interfaceText("Low [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
        // A pause can last until the week starts over: then the day says more than the hour.
        case .paused(let date?) where date.timeIntervalSince(now) >= 86_400: interfaceText("Back on \(day(date)) [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
        case .fiveHourBack(let date), .paused(let date): date.map { interfaceText("Back at \(clock($0)) [Quota Board]") } // perf-ok: drawn once per timeline entry, in the widget extension
        case .fiveHourLow(let left), .fiveHourLeft(let left): "5h \(left)%"
        case .fiveHourUnlimited: interfaceText("5h no limit [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
        case .fiveHourUnknown: interfaceText("5h no data [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
        case .off: interfaceText("Unavailable [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
        case .old(let date): date.map { since($0, at: now) } ?? interfaceText("Date unknown [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
        case .noData: interfaceText("No data [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
        }
    }

    /// The same line where nothing beside it says which limit it is about.
    static func whole(_ face: QuotaFace, at now: Date) -> String {
        if case .fiveHourBack(let date?) = face.line { return interfaceText("5h back at \(clock(date)) [Quota Board]") } // perf-ok: drawn once per timeline entry, in the widget extension
        return line(face, at: now)
    }

    /// One maker's accounts for VoiceOver: "Claude: Ultra, 60% of the week left, No 5h cap; Pro, …".
    static func spoken(_ maker: String, _ faces: [QuotaFace], at now: Date) -> String {
        maker + ": " + faces.map { face in
            let known = face.percent.map { percent in
                let left = "\(percent)%"
                return interfaceText("\(left) of the week left [Quota Board]") // perf-ok: drawn once per timeline entry, in the widget extension
            }
            let old = face.isOld && (face.hasOldTag || face.frozen) && !face.needsWeekWords ? old : nil
            let paused = face.paused && back(face, at: now) != nil ? reason(face) : nil
            return [face.name, known ?? (face.needsWeekWords ? week(face) : nil), old, paused, whole(face, at: now), stoppedSince(face, at: now)].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: ", ")
        }.joined(separator: "; ")
    }

    /// When an old reading is from: the time if that was today, else the day. A time alone would pass yesterday's off as today's.
    static func since(_ date: Date, at now: Date) -> String {
        Calendar.current.isDate(date, inSameDayAs: now) ? clock(date) : monthDay(date)
    }

    /// "03:30" in every language: a 12-hour clock's day period has no room here.
    static func clock(_ date: Date) -> String {
        let parts = Calendar.current.dateComponents([.hour, .minute], from: date)
        return String(format: "%02d:%02d", parts.hour ?? 0, parts.minute ?? 0)
    }

    /// The weekday; a reset is never more than a week away.
    static func day(_ date: Date) -> String {
        date.formatted(Date.FormatStyle(locale: interfaceTextLocale).weekday(.abbreviated))
    }

    private static func monthDay(_ date: Date) -> String {
        let parts = Calendar.current.dateComponents([.month, .day], from: date)
        return "\(parts.month ?? 0)/\(parts.day ?? 0)"
    }
}
