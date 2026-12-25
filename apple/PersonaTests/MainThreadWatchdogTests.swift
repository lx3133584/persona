#if DEBUG || PERF_SIGNPOST
import QuartzCore
import XCTest
import os
@testable import Persona

final class MainThreadWatchdogTests: XCTestCase {
    @MainActor func testCapturesABlockedMainThreadWithItsBacktrace() {
        let watchdog = MainThreadWatchdog.shared
        watchdog.stop()
        watchdog.start(threshold: 0.1, interval: 0.01)
        defer { watchdog.stop() }
        watchdog.reset()

        // Keep the main thread in this test method: the signal handler must sample this stack, not the run loop after it.
        let until = CACurrentMediaTime() + 0.25
        var reportedWhileBlocked = false
        while CACurrentMediaTime() < until {
            if watchdog.snapshot.count == 1 { reportedWhileBlocked = true }
        }
        XCTAssertTrue(reportedWhileBlocked, "a persistent block must be visible before the main thread answers again")

        let deadline = Date.now.addingTimeInterval(2)
        var report = watchdog.snapshot
        while Date.now < deadline {
            report = watchdog.snapshot
            let stack = report.longest.first?.backtrace.joined(separator: "\n") ?? ""
            if report.maxMS >= 200, stack.contains("PersonaTests") { break }
            RunLoop.current.run(mode: .default, before: Date.now.addingTimeInterval(0.01))
        }
        XCTAssertEqual(report.count, 1)
        XCTAssertGreaterThanOrEqual(report.maxMS, 100)
        guard let block = report.longest.first else { return XCTFail("no main-thread block was recorded") }
        XCTAssertEqual(block.durationMS, report.maxMS)
        let stack = block.backtrace.joined(separator: "\n")
        XCTAssertTrue(stack.contains("PersonaTests") && stack.contains("testCapturesABlocked"),
                      "the sampled stack must contain the deliberately blocked test method: \(block.backtrace)")
    }

    @MainActor func testResponsiveMainThreadStaysQuiet() {
        let watchdog = MainThreadWatchdog.shared
        watchdog.stop()
        watchdog.start(threshold: 0.1, interval: 0.005)
        defer { watchdog.stop() }
        watchdog.reset()

        let deadline = Date.now.addingTimeInterval(0.25)
        while Date.now < deadline {
            RunLoop.current.run(mode: .default, before: Date.now.addingTimeInterval(0.01))
        }
        XCTAssertEqual(watchdog.snapshot.count, 0)
        XCTAssertEqual(watchdog.snapshot.maxMS, 0)
        XCTAssertTrue(watchdog.snapshot.longest.isEmpty)
    }

    /// The suspended thread may be inside `malloc`: a sampler that allocates before it resumes it waits for that thread's
    /// lock for ever, and a Debug app froze that way. Counted, not provoked: the freeze needs both on the same lock.
    @MainActor func testASampleAllocatesNothing() throws {
        guard let symbol = dlsym(UnsafeMutableRawPointer(bitPattern: -2), "malloc_logger") else { throw XCTSkip("no malloc_logger") }
        let logger = symbol.assumingMemoryBound(to: MallocLogger?.self)
        let started = DispatchSemaphore(value: 0), end = DispatchSemaphore(value: 0)
        let port = OSAllocatedUnfairLock(initialState: thread_act_t(0))
        let park: @Sendable () -> Void = {
            port.withLock { $0 = pthread_mach_thread_np(pthread_self()) }
            started.signal()
            end.wait()
        }
        Thread(block: park).start()
        defer { end.signal() }
        started.wait()
        let parked = port.withLock { $0 }
        let buffer = UnsafeMutablePointer<UInt64>.allocate(capacity: 66)
        defer { buffer.deallocate() }

        mallocs.pointee = 0
        logger.pointee = countMalloc
        free(malloc(40))
        logger.pointee = nil
        XCTAssertGreaterThan(mallocs.pointee, 0, "allocations are not counted, so the check below says nothing")

        mallocs.pointee = 0
        logger.pointee = countMalloc
        let sample = MainThreadStack.sample(parked, buffer: buffer, capacity: 66)
        logger.pointee = nil
        XCTAssertEqual(mallocs.pointee, 0, "the sampler allocates")
        XCTAssertGreaterThan(sample.count, 2)
    }
}

/// libmalloc's hook, called for every allocation (what malloc stack logging uses).
private typealias MallocLogger = @convention(c) (UInt32, UInt, UInt, UInt, UInt, UInt32) -> Void

/// The main thread's allocations. A pointer: the hook runs inside `malloc`, where reading a `var` could allocate.
private nonisolated(unsafe) let mallocs = UnsafeMutablePointer<Int>.allocate(capacity: 1)

private nonisolated let countMalloc: MallocLogger = { type, _, _, _, _, _ in
    if type & 2 != 0, pthread_main_np() != 0 { mallocs.pointee += 1 }
}
#endif
