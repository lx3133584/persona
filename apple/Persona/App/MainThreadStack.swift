import Darwin
import Foundation
import MachO

/// The main thread's return addresses, read from another thread (the DEBUG `MainThreadWatchdog` and Developing Persona's
/// `DevHangRecorder`, #28858) while it is suspended.
///
/// The suspended thread may hold any lock, the allocator's too. Whatever `sample` allocates or locks before it resumes the
/// thread can wait for that lock for ever, and the app freezes with it. So the whole suspended stretch is in `sample`, and
/// `@_noLocks` makes the compiler refuse, in Debug as in Release, code there that allocates, locks or looks a type up in
/// the Swift runtime. `scripts/test/test_apple_suspended_thread.py` keeps threads from being suspended anywhere else.
nonisolated enum MainThreadStack {
    private struct Frame {
        var next: UInt64 = 0
        var returnAddress: UInt64 = 0
    }

    /// Without the pointer-authentication bits (MACH_VM_ADDRESS_MASK), every valid user address bit kept.
    static func strip(_ value: UInt64) -> UInt64 {
        #if arch(arm64)
        return value & 0x00007FFFFFFFFFFF
        #else
        return value
        #endif
    }

    // The system calls `sample` makes. The compiler cannot see into C, so it takes each on trust: one call and nothing else.
    @_semantics("no_performance_analysis")
    private static func suspend(_ thread: thread_act_t) -> kern_return_t { thread_suspend(thread) }
    @_semantics("no_performance_analysis")
    private static func resume(_ thread: thread_act_t) -> kern_return_t { thread_resume(thread) }
    @_semantics("no_performance_analysis")
    private static func getState(_ thread: thread_act_t, _ flavor: thread_state_flavor_t, _ state: thread_state_t,
                                 _ count: UnsafeMutablePointer<mach_msg_type_number_t>) -> kern_return_t {
        thread_get_state(thread, flavor, state, count)
    }
    @_semantics("no_performance_analysis")
    private static func read(_ task: vm_map_read_t, _ address: vm_address_t, _ size: vm_size_t, _ into: UnsafeMutableRawPointer,
                             _ count: UnsafeMutablePointer<vm_size_t>) -> kern_return_t {
        vm_read_overwrite(task, address, size, vm_address_t(UInt(bitPattern: into)), count)
    }

    private static func readFrame(_ task: vm_map_read_t, _ address: UInt64) -> Frame? {
        var frame = Frame()
        var out = vm_size_t()
        let result = read(task, vm_address_t(address), vm_size_t(MemoryLayout<Frame>.size), &frame, &out)
        guard result == KERN_SUCCESS, Int(out) == MemoryLayout<Frame>.size else { return nil }
        return frame
    }

    /// Suspends `thread`, copies its pc, link register and frame-pointer chain into `buffer`, innermost first, and resumes
    /// it. `result` is `thread_get_state`'s, when `suspended` is KERN_SUCCESS.
    @_noLocks
    static func sample(_ thread: thread_act_t, buffer: UnsafeMutablePointer<UInt64>, capacity: Int)
        -> (count: Int, suspended: kern_return_t, result: kern_return_t) {
        // Read before the thread stops: a Debug build reads a global through the Swift runtime, whose first use on a thread
        // allocates, and `@_noLocks` does not count that.
        let task = mach_task_self_
        let suspended = suspend(thread)
        guard suspended == KERN_SUCCESS else { return (0, suspended, suspended) }
        let captured = capture(thread, of: task, buffer: buffer, capacity: capacity)
        _ = resume(thread)
        return (captured.count, suspended, captured.result)
    }

    private static func capture(_ thread: thread_act_t, of task: vm_map_read_t, buffer: UnsafeMutablePointer<UInt64>,
                                capacity: Int) -> (count: Int, result: kern_return_t) {
        var pc: UInt64 = 0
        var lr: UInt64 = 0
        var fp: UInt64 = 0
        #if arch(arm64)
        var state = arm_thread_state64_t()
        var count = mach_msg_type_number_t(MemoryLayout<arm_thread_state64_t>.size / MemoryLayout<natural_t>.size)
        let result = withUnsafeMutablePointer(to: &state) {
            $0.withMemoryRebound(to: natural_t.self, capacity: Int(count)) {
                getState(thread, ARM_THREAD_STATE64, $0, &count)
            }
        }
        if result == KERN_SUCCESS {
            pc = strip(UInt64(state.__pc))
            lr = strip(UInt64(state.__lr))
            fp = strip(UInt64(state.__fp))
        }
        #elseif arch(x86_64)
        var state = x86_thread_state64_t()
        var count = mach_msg_type_number_t(MemoryLayout<x86_thread_state64_t>.size / MemoryLayout<natural_t>.size)
        let result = withUnsafeMutablePointer(to: &state) {
            $0.withMemoryRebound(to: natural_t.self, capacity: Int(count)) {
                getState(thread, x86_THREAD_STATE64, $0, &count)
            }
        }
        if result == KERN_SUCCESS {
            pc = UInt64(state.__rip)
            fp = UInt64(state.__rbp)
        }
        #else
        let result = KERN_FAILURE
        #endif
        guard result == KERN_SUCCESS else { return (0, result) }

        var frames = 0
        if pc != 0, frames < capacity {
            buffer[frames] = pc
            frames += 1
        }
        if lr != 0, lr != pc, frames < capacity {
            buffer[frames] = lr
            frames += 1
        }
        var steps = 0
        while steps < capacity + 2 {
            steps += 1
            guard frames < capacity, fp != 0, fp & 0x7 == 0, let frame = readFrame(task, fp) else { break }
            let returnAddress = strip(frame.returnAddress)
            if returnAddress != 0 {
                buffer[frames] = returnAddress
                frames += 1
            }
            let next = strip(frame.next)
            guard next > fp, next - fp < 16 * 1024 * 1024 else { break }
            fp = next
        }
        return (frames, result)
    }

    /// One frame as a crash report gives it: the binary, its UUID and the offset into it, and the symbol where the system
    /// has one to give (the app's own are stripped from a Release build; the binary, UUID and offset symbolicate it).
    struct Located: Equatable, Sendable {
        var image: String
        var uuid: String?
        var offset: UInt64
        var symbol: String?

        var json: [String: Any] {
            var f: [String: Any] = ["image": image, "offset": offset]
            if let uuid { f["uuid"] = uuid }
            if let symbol { f["symbol"] = symbol }
            return f
        }
    }

    /// Where each address lies (`dladdr`). Off the sampled thread, after it was resumed.
    static func locate(_ addresses: [UInt64]) -> [Located] {
        var uuids: [UInt: String?] = [:]
        return addresses.map { address in
            var info = Dl_info()
            guard let pointer = UnsafeRawPointer(bitPattern: UInt(address)), dladdr(pointer, &info) != 0,
                  let base = info.dli_fbase else {
                return Located(image: "?", uuid: nil, offset: address, symbol: nil)
            }
            let key = UInt(bitPattern: base)
            let image = info.dli_fname.map { URL(fileURLWithPath: String(cString: $0)).lastPathComponent } ?? "?"
            if uuids[key] == nil { uuids[key] = uuid(of: base) }
            var symbol: String?
            if let name = info.dli_sname {
                let text = String(cString: name)
                if text != "<redacted>" { symbol = text }
            }
            return Located(image: image, uuid: uuids[key] ?? nil, offset: UInt64(UInt(bitPattern: pointer) - key), symbol: symbol)
        }
    }

    /// The Mach-O header's LC_UUID at `base`, as a crash report writes it.
    private static func uuid(of base: UnsafeMutableRawPointer) -> String? {
        let header = base.assumingMemoryBound(to: mach_header_64.self)
        guard header.pointee.magic == MH_MAGIC_64 else { return nil }
        var command = UnsafeRawPointer(base).advanced(by: MemoryLayout<mach_header_64>.size)
        for _ in 0..<header.pointee.ncmds {
            let load = command.assumingMemoryBound(to: load_command.self).pointee
            if load.cmd == UInt32(LC_UUID) {
                let id = command.assumingMemoryBound(to: uuid_command.self).pointee.uuid
                return UUID(uuid: id).uuidString
            }
            command = command.advanced(by: Int(load.cmdsize))
        }
        return nil
    }
}
