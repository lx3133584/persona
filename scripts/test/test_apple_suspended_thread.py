"""While a thread of the app is suspended, nothing may allocate or take a lock: the thread may hold the allocator's lock,
and whoever suspended it then waits for ever, and the app freezes with it (docs/lessons/ios.md, "A thread that suspends
another must not allocate").

The compiler checks that for a function marked `@_noLocks`. This keeps the check in place: threads are suspended only in
`MainThreadStack.sample`, which has the mark and resumes them, and the functions the compiler takes on trust
(`@_semantics("no_performance_analysis")`) are each one system call and nothing else. The one thing the mark lets through is
reading a global, whose first use on a thread allocates in a Debug build: `mach_task_self_` is read before the thread stops.
"""

from pathlib import Path
import re
import sys
import unittest

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts" / "i18n"))
import apple_comments  # noqa: E402

HOME = "apple/Persona/App/MainThreadStack.swift"
SUSPEND = re.compile(r"\b(?:thread|task|pthread)_suspend\w*\s*\(")
TRUST = re.compile(r'@_semantics\(\s*"no_performance_analysis"\s*\)')
# The system calls a sample needs. Each is a kernel call: it allocates nothing and takes no lock in the app.
TRUSTED = re.compile(
    r"\s*private static func (?P<name>\w+)\([^{}]*\) -> kern_return_t \{\s*"
    r"(?:thread_suspend|thread_resume|thread_get_state|vm_read_overwrite)\((?P<args>[^{};\n]*)\)\s*\}")
# Its arguments are the function's own parameters, one of them as the address the kernel wants.
ADDRESS = "vm_address_t(UInt(bitPattern: into))"
SAMPLE = re.compile(r"@_noLocks\s+static func sample\(.*?\n    \}\n", re.S)
# `sample` opens with the read and stops the thread next, so the read cannot end up in something called later.
STRETCH = re.compile(r"\{\s*let task = mach_task_self_\s+let suspended = suspend\(thread\)\s.*\bresume\(thread\)", re.S)


def problems(path: str, src: str) -> list[str]:
    """What is wrong in one Swift file, comments ignored."""
    if path != HOME and not SUSPEND.search(src) and not TRUST.search(src):
        return []  # nothing to look at; reading the comments of every file takes seconds
    code = apple_comments.strip(src)
    found = []
    trusted = [TRUSTED.match(code, m.end()) for m in TRUST.finditer(code)]
    if any(not m or not re.fullmatch(r"[\w\s,]*", m["args"].replace(ADDRESS, "")) for m in trusted):
        found.append("a function the compiler takes on trust is more than one system call")
    if path != HOME:
        if SUSPEND.search(code):
            found.append("suspends a thread: use MainThreadStack.sample")
        return found
    sample = SAMPLE.search(code)
    if not sample:
        return found + ["`sample` is not marked @_noLocks: the compiler no longer checks the suspended stretch"]
    if len(SUSPEND.findall(code)) != 1 or len(re.findall(r"(?<!func )\bsuspend\(", code)) != 1:
        found.append("suspends a thread in more than one place")
    if not STRETCH.search(sample.group()):
        found.append("`sample` does not open with reading mach_task_self_ and suspending the thread, then resume it")
    if code.count("mach_task_self_") != 1:
        found.append("mach_task_self_ is read again while the thread is suspended")
    return found


class SuspendedThreadTests(unittest.TestCase):
    def test_the_apple_sources(self):
        found = []
        for path in apple_comments.sources():
            if path.endswith(".swift"):
                name = Path(path).relative_to(ROOT).as_posix()
                found += [f"{name}: {p}" for p in problems(name, Path(path).read_text(errors="replace"))]
        self.assertEqual(found, [])

    def test_what_is_found(self):
        src = (ROOT / HOME).read_text()
        self.assertEqual(problems(HOME, src), [])
        self.assertTrue(problems(HOME, src.replace("    @_noLocks\n", "")))
        self.assertTrue(problems(HOME, src.replace("{ thread_suspend(thread) }", "{ note(); return thread_suspend(thread) }")))
        self.assertTrue(problems(HOME, src.replace("{ thread_resume(thread) }", "{ free(thread) }")))
        self.assertTrue(problems(HOME, src.replace("_ = resume(thread)", "")))
        self.assertTrue(problems(HOME, src.replace("vm_read_overwrite(task,", "vm_read_overwrite(mach_task_self_,")))
        self.assertTrue(problems(HOME, src.replace("readFrame(task, fp)", "readFrame(mach_task_self_, fp)")))
        self.assertTrue(problems(HOME, src.replace("thread_get_state(thread,", "thread_get_state(current(),")))
        task = "        let task = mach_task_self_\n"
        self.assertTrue(problems(HOME, src.replace(task, "").replace("guard suspended", task.strip() + "\n        guard suspended")))
        later = src.replace(task, "        func now() -> vm_map_read_t {\n    " + task + "            return task\n        }\n")
        self.assertTrue(problems(HOME, later.replace("of: task, buffer", "of: now(), buffer")))
        self.assertTrue(problems(HOME, src + "extension MainThreadStack { static func f() { _ = suspend(1) } }"))
        self.assertTrue(problems("apple/Persona/A.swift", "func f() { guard thread_suspend(main) == KERN_SUCCESS else { return } }"))
        self.assertEqual(problems("apple/Persona/A.swift", '// thread_suspend(main)\nlet s = "thread_suspend failed (1)"'), [])


if __name__ == "__main__":
    unittest.main()
