import Foundation
import Observation

@MainActor @Observable
final class FeedBuffer {
    @ObservationIgnored private var storage: [FeedItem] = []
    @ObservationIgnored private var positions: [String: Int] = [:]
    @ObservationIgnored private var pinned: Set<String> = []

    var rows: [FeedItem] {
        access(keyPath: \.rows)
        return storage
    }

    func item(_ id: String) -> FeedItem? {
        access(keyPath: \.rows)
        return positions[id].map { storage[$0] }
    }
    func contains(_ id: String) -> Bool { positions[id] != nil }
    var timelineCount: Int { storage.count - pinned.count }
    func resetPending() { pinned.removeAll(keepingCapacity: true) }

    private func reindex(from start: Int) {
        for index in start..<storage.count { positions[storage[index].id] = index }
    }

    func insert(_ items: [FeedItem], pending: [FeedItem] = []) {
        guard !items.isEmpty else { return }
        var seen: Set<String> = []
        let changes = items.reversed().filter { seen.insert($0.id).inserted && item($0.id) != $0 }
        pinned.subtract(changes.map(\.id))
        pinned.formUnion(pending.map(\.id))
        guard !changes.isEmpty else { return }
        withMutation(keyPath: \.rows) {
            var additions: [FeedItem] = []
            var moved: Set<Int> = []
            var ordered = true
            for value in changes.reversed() {
                if let index = positions[value.id] {
                    if storage[index].at == value.at { storage[index] = value; continue }
                    moved.insert(index)
                }
                if let last = additions.last, (last.at, last.id) > (value.at, value.id) { ordered = false }
                additions.append(value)
            }
            guard !additions.isEmpty else { return }
            if !ordered { additions.sort { ($0.at, $0.id) < ($1.at, $1.id) } }
            let first = additions[0]
            var lower = 0, upper = storage.count
            while lower < upper {
                let mid = (lower + upper) / 2, value = storage[mid]
                if (value.at, value.id) < (first.at, first.id) { lower = mid + 1 } else { upper = mid }
            }
            let start = min(lower, moved.min() ?? lower)
            if start == storage.count {
                storage.append(contentsOf: additions)
            } else {
                var suffix: [FeedItem] = []
                var next = 0
                for index in start..<storage.count where !moved.contains(index) {
                    let value = storage[index]
                    while next < additions.count && (additions[next].at, additions[next].id) < (value.at, value.id) {
                        suffix.append(additions[next])
                        next += 1
                    }
                    suffix.append(value)
                }
                suffix.append(contentsOf: additions[next...])
                storage.replaceSubrange(start..., with: suffix)
            }
            reindex(from: start)
        }
    }

    func trim(to limit: Int, keeping keep: (FeedItem) -> Bool) {
        guard storage.count > limit else { return }
        let cut = storage.count - limit
        let kept = storage.prefix(cut).reversed().filter { pinned.contains($0.id) || keep($0) }.reversed()
        guard kept.count < cut else { return }
        withMutation(keyPath: \.rows) {
            storage.replaceSubrange(..<cut, with: kept)
            positions.removeAll(keepingCapacity: true)
            reindex(from: 0)
        }
    }
}
