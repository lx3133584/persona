import Foundation
import os
import Testing
@testable import Persona

/// `AppModel.assistantCurrent` must not redundantly write `UserDefaults` (which wakes every `@AppStorage` view and
/// blocks on `cfprefsd`, see `StoredValue.swift`) on repeated `nil -> nil` or `k -> k` assignments, while still
/// recording the initial explicit New Chat selection (`AssistantCurrentTests`).
@MainActor @Suite(.serialized) struct AppModelAssistantCurrentTests {
    private func keepingDefaults(_ body: () -> Void) {
        let saved = UserDefaults.standard.object(forKey: "assistant.current")
        defer {
            if let saved {
                UserDefaults.standard.set(saved, forKey: "assistant.current")
            } else {
                UserDefaults.standard.removeObject(forKey: "assistant.current")
            }
        }
        body()
    }

    private func countDefaultsWrites(_ body: () -> Void) -> Int {
        let notifications = OSAllocatedUnfairLock(initialState: 0)
        let token = NotificationCenter.default.addObserver(
            forName: UserDefaults.didChangeNotification,
            object: UserDefaults.standard,
            queue: nil
        ) { _ in
            notifications.withLock { $0 += 1 }
        }
        defer { NotificationCenter.default.removeObserver(token) }
        body()
        return notifications.withLock { $0 }
    }

    @Test func repeatedNilAssignmentDoesNotWriteUserDefaults() {
        keepingDefaults {
            UserDefaults.standard.set("", forKey: "assistant.current")
            let model = AppModel()
            model.assistantCurrent = nil

            let writes = countDefaultsWrites {
                for _ in 0..<5 {
                    model.assistantCurrent = nil
                }
            }
            #expect(writes == 0, "repeated nil -> nil must not rewrite UserDefaults")
            #expect(UserDefaults.standard.string(forKey: "assistant.current") == "")
        }
    }

    @Test func repeatedSameSessionAssignmentDoesNotWriteUserDefaults() {
        keepingDefaults {
            let key = SessionKey(machineID: "server", sessionID: "chat-1")
            let model = AppModel()
            model.assistantCurrent = key
            #expect(UserDefaults.standard.string(forKey: "assistant.current") == key.path)

            let writes = countDefaultsWrites {
                for _ in 0..<5 {
                    model.assistantCurrent = key
                }
            }
            #expect(writes == 0, "repeated k -> k must not rewrite UserDefaults")
        }
    }

    @Test func realTransitionsPersistAndFirstNilRecordsExplicitChoice() {
        keepingDefaults {
            UserDefaults.standard.removeObject(forKey: "assistant.current")
            let model = AppModel()
            let key = SessionKey(machineID: "server", sessionID: "chat-2")

            // First explicit nil when nothing was ever stored persists "".
            let initialWrites = countDefaultsWrites { model.assistantCurrent = nil }
            #expect(initialWrites == 1)
            #expect(UserDefaults.standard.string(forKey: "assistant.current") == "")

            // Subsequent nil -> nil does not write again.
            let redundantWrites = countDefaultsWrites { model.assistantCurrent = nil }
            #expect(redundantWrites == 0)

            // Transition nil -> key writes once.
            let openWrites = countDefaultsWrites { model.assistantCurrent = key }
            #expect(openWrites == 1)
            #expect(UserDefaults.standard.string(forKey: "assistant.current") == key.path)

            // Transition key -> nil writes once.
            let clearWrites = countDefaultsWrites { model.assistantCurrent = nil }
            #expect(clearWrites == 1)
            #expect(UserDefaults.standard.string(forKey: "assistant.current") == "")

            // If UserDefaults holds a stale mismatched value while in-memory state is already nil, an explicit nil
            // assignment repairs it once and subsequent nil assignments perform zero writes.
            UserDefaults.standard.set("server/stale", forKey: "assistant.current")
            let repairWrites = countDefaultsWrites { model.assistantCurrent = nil }
            #expect(repairWrites == 1)
            #expect(UserDefaults.standard.string(forKey: "assistant.current") == "")
            let afterRepairWrites = countDefaultsWrites { model.assistantCurrent = nil }
            #expect(afterRepairWrites == 0)
        }
    }
}
