import Foundation
import Observation

@MainActor @Observable
final class FeedBuffer {
    @ObservationIgnored private var storage: [FeedItem] = []
    @ObservationIgnored private var positions: [String: Int] = [:]
    @ObservationIgnored private var pinned: Set<String> = []
    @ObservationIgnored private var messageStorage: [FeedItem] = []
    @ObservationIgnored private var taskRefStorage: [String: Date] = [:]

    var rows: [FeedItem] {
        access(keyPath: \.rows)
        return storage
    }

    /// `.message` feed items in timeline order: mutates only when a message card changes, not on task/receipt/view rows (P5).
    var messages: [FeedItem] {
        access(keyPath: \.messages)
        return messageStorage
    }

    /// First feed timestamp per referenced to-do id (`.task`/`.receipt`/`.review`/`.report`): mutates only when the
    /// referenced to-do set or earliest timestamp changes, never on repeated updates for an already-known to-do.
    var taskRefDates: [String: Date] {
        access(keyPath: \.taskRefDates)
        return taskRefStorage
    }

    func item(_ id: String) -> FeedItem? {
        access(keyPath: \.rows)
        return positions[id].map { storage[$0] }
    }

    /// Lookup among `.message` items only: subscribes to `\.messages`, never `\.rows`, so task/receipt/view feed
    /// updates do not invalidate observers checking message card state (P5).
    func messageItem(_ id: String) -> FeedItem? {
        access(keyPath: \.messages)
        return messageStorage.first { $0.id == id }
    }
    func contains(_ id: String) -> Bool { positions[id] != nil }
    var timelineCount: Int { storage.count - pinned.count }
    func resetPending() { pinned.removeAll(keepingCapacity: true) }

    private func reindex(from start: Int) {
        for index in start..<storage.count { positions[storage[index].id] = index }
    }

    private func syncDerived() {
        var nextMessages: [FeedItem] = []
        var nextTaskRefs: [String: Date] = [:]
        for item in storage {
            if item.kind == .message {
                nextMessages.append(item)
            } else if let ref = item.ref, [.task, .receipt, .review, .report].contains(item.kind), nextTaskRefs[ref] == nil {
                nextTaskRefs[ref] = item.at
            }
        }
        if nextMessages != messageStorage {
            withMutation(keyPath: \.messages) { messageStorage = nextMessages }
        }
        if nextTaskRefs != taskRefStorage {
            withMutation(keyPath: \.taskRefDates) { taskRefStorage = nextTaskRefs }
        }
    }

    func insert(_ items: [FeedItem], pending: [FeedItem] = []) {
        guard !items.isEmpty else { return }
        var seen: Set<String> = []
        let changes = items.reversed().filter { seen.insert($0.id).inserted && positions[$0.id].map { storage[$0] } != $0 }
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
        syncDerived()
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
        syncDerived()
    }
}
