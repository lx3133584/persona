// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { applyAssistantDictationConfig } from "../../lib/dictation-config";
const hubMock = vi.hoisted(() => ({ instances: [] as { callbacks: { ready: () => void; text: (text: string) => void; error: (code: string) => void }; start: ReturnType<typeof vi.fn>; stop: ReturnType<typeof vi.fn>; cancel: ReturnType<typeof vi.fn>; dispose: ReturnType<typeof vi.fn> }[] }));
vi.mock("./dictation-hub", () => ({ HubDictationSession: class {
  start = vi.fn(async () => {}); stop = vi.fn(); cancel = vi.fn(); dispose = vi.fn();
  constructor(public callbacks: { ready: () => void; text: (text: string) => void; error: (code: string) => void }) { hubMock.instances.push(this); }
} }));
import { DictationEngine, dictationAvailable, joinTranscript, normalizeLanguage } from "./dictation-engine";

class MockRecognition {
  static instances: MockRecognition[] = [];
  lang = ""; continuous = false; interimResults = false;
  onstart: (() => void) | null = null; onend: (() => void) | null = null;
  onspeechstart: (() => void) | null = null; onspeechend: (() => void) | null = null;
  onresult: ((event: never) => void) | null = null; onerror: ((event: { error: string }) => void) | null = null;
  start() { MockRecognition.instances.push(this); this.onstart?.(); }
  stop() {} abort() {}
  result(text: string, final = false) { this.onresult?.({ results: [{ 0: { transcript: text }, isFinal: final }] } as never); }
}
const callbacks = () => ({ phase: vi.fn(), text: vi.fn(), error: vi.fn(), level: vi.fn(), done: vi.fn() });
beforeEach(() => { vi.useFakeTimers(); MockRecognition.instances = []; hubMock.instances = []; applyAssistantDictationConfig({}); vi.stubGlobal("isSecureContext", true); vi.stubGlobal("SpeechRecognition", MockRecognition); });
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });
describe("dictation", () => {
  it("prefers the hub and falls back silently before text", () => {
    vi.stubGlobal("navigator", { ...navigator, mediaDevices: { getUserMedia: vi.fn() } });
    applyAssistantDictationConfig({ dictation_transcription_mode: "auto", dictation_transcription_ready: true });
    const c = callbacks(), e = new DictationEngine(c); e.start();
    expect(hubMock.instances).toHaveLength(1); expect(MockRecognition.instances).toHaveLength(0);
    hubMock.instances[0].callbacks.error("upstream_busy");
    expect(MockRecognition.instances).toHaveLength(1); expect(c.error).not.toHaveBeenCalled(); e.cancel();
  });
  it("keeps device and hub choices explicit", () => {
    vi.stubGlobal("navigator", { ...navigator, mediaDevices: { getUserMedia: vi.fn() } });
    applyAssistantDictationConfig({ dictation_transcription_mode: "device", dictation_transcription_ready: true });
    const local = new DictationEngine(callbacks()); local.start(); expect(MockRecognition.instances).toHaveLength(1); local.cancel();
    applyAssistantDictationConfig({ dictation_transcription_mode: "hub", dictation_transcription_ready: true });
    const c = callbacks(), remote = new DictationEngine(c); remote.start();
    hubMock.instances[0].callbacks.error("upstream_failed"); expect(c.error).toHaveBeenCalledWith("upstream_failed"); expect(MockRecognition.instances).toHaveLength(1);
  });
  it.each(["not-allowed", "audio-capture"])("reports microphone errors without falling back: %s", code => {
    vi.stubGlobal("navigator", { ...navigator, mediaDevices: { getUserMedia: vi.fn() } });
    applyAssistantDictationConfig({ dictation_transcription_mode: "auto", dictation_transcription_ready: true });
    const c = callbacks(), e = new DictationEngine(c); e.start(); hubMock.instances[0].callbacks.error(code);
    expect(c.error).toHaveBeenCalledWith(code); expect(MockRecognition.instances).toHaveLength(0);
  });
  it("does not replace recognized hub text with a device fallback", () => {
    vi.stubGlobal("navigator", { ...navigator, mediaDevices: { getUserMedia: vi.fn() } });
    applyAssistantDictationConfig({ dictation_transcription_mode: "auto", dictation_transcription_ready: true });
    const c = callbacks(), e = new DictationEngine(c); e.start();
    hubMock.instances[0].callbacks.text("already heard"); hubMock.instances[0].callbacks.error("upstream_failed");
    expect(c.text).toHaveBeenCalledWith("already heard"); expect(c.error).toHaveBeenCalledWith("upstream_failed"); expect(MockRecognition.instances).toHaveLength(0);
  });
  it("exposes ready hub dictation without browser speech", () => {
    vi.stubGlobal("SpeechRecognition", undefined);
    vi.stubGlobal("navigator", { ...navigator, mediaDevices: { getUserMedia: vi.fn() } });
    applyAssistantDictationConfig({ dictation_transcription_mode: "auto", dictation_transcription_ready: true });
    expect(dictationAvailable()).toBe(true);
  });
  it("joins English boundaries without adding spaces around CJK", () => {
    expect(joinTranscript("hello", "world")).toBe("hello world");
    expect(joinTranscript("你好", "世界")).toBe("你好世界");
    expect(normalizeLanguage("zh-Hans")).toBe("zh-CN");
    expect(normalizeLanguage("zh-Hant")).toBe("zh-TW");
  });
  it("keeps interim text through stop and a bounded finishing timeout", () => {
    const c = callbacks(), e = new DictationEngine(c); e.start();
    MockRecognition.instances[0].result("unfinished"); e.stop();
    vi.advanceTimersByTime(1200);
    expect(c.text).toHaveBeenLastCalledWith("unfinished");
    expect(c.phase).toHaveBeenLastCalledWith("idle");
    expect(c.done).toHaveBeenCalledWith(false);
  });
  it("restarts after silence and retains previous text", () => {
    const c = callbacks(), e = new DictationEngine(c); e.start();
    MockRecognition.instances[0].result("first"); MockRecognition.instances[0].onend?.();
    vi.advanceTimersByTime(120);
    MockRecognition.instances[1].result("second");
    expect(c.text).toHaveBeenLastCalledWith("first second");
    e.cancel(); expect(c.done).toHaveBeenCalledWith(true);
  });
  it("restarts on no-speech without an error", () => {
    const c = callbacks(), e = new DictationEngine(c); e.start();
    MockRecognition.instances[0].onerror?.({ error: "no-speech" });
    vi.advanceTimersByTime(120);
    expect(MockRecognition.instances).toHaveLength(2);
    expect(c.error).not.toHaveBeenCalled();
    e.cancel();
  });
  it("classifies errors and does not report silence", () => {
    const c = callbacks(), e = new DictationEngine(c); e.start();
    MockRecognition.instances[0].onerror?.({ error: "network" });
    expect(c.error).toHaveBeenCalledWith("network");
    expect(c.done).toHaveBeenCalledWith(false);
  });
  it("requires a secure browser and never falls back in a desktop shell", () => {
    expect(dictationAvailable()).toBe(true);
    vi.stubGlobal("isSecureContext", false); expect(dictationAvailable()).toBe(false);
    vi.stubGlobal("personaDesktop", { dictationSupported: () => false }); expect(dictationAvailable()).toBe(false);
    vi.stubGlobal("personaDesktop", { dictationSupported: () => true }); expect(dictationAvailable()).toBe(true);
  });
});

it("forwards native events and preserves the final transcript", async () => {
  type Event = import("../../lib/desktop-types").DesktopDictationEvent;
  let emit!: (event: Event) => void;
  const bridge = {
    dictationSupported: () => true,
    startDictation: vi.fn(async () => ({ ok: true })),
    stopDictation: vi.fn(), cancelDictation: vi.fn(),
    onDictationEvent: (callback: (event: Event) => void) => { emit = callback; return vi.fn(); },
  };
  vi.stubGlobal("personaDesktop", bridge);
  const c = callbacks(), engine = new DictationEngine(c);
  engine.start();
  await Promise.resolve();
  emit({ type: "ready" }); emit({ type: "level", rms: 0.6 });
  emit({ type: "transcript", text: "partial", final: false });
  engine.stop();
  expect(bridge.stopDictation).toHaveBeenCalledOnce();
  emit({ type: "done", text: "complete" });
  expect(c.level).toHaveBeenCalledWith(0.6);
  expect(c.text).toHaveBeenLastCalledWith("complete");
  expect(c.done).toHaveBeenCalledWith(false);
  expect(c.phase).toHaveBeenLastCalledWith("idle");
});

it("stops immediately while the native backend is starting", async () => {
  let rejectStart!: (reason: Error) => void;
  const bridge = { startDictation: vi.fn(() => new Promise((_resolve, reject) => { rejectStart = reject; })), cancelDictation: vi.fn(), onDictationEvent: () => vi.fn() };
  vi.stubGlobal("personaDesktop", bridge);
  const c = callbacks(), engine = new DictationEngine(c);
  engine.start(); engine.stop();
  expect(bridge.cancelDictation).toHaveBeenCalledOnce();
  expect(c.phase.mock.calls.map(([phase]) => phase)).toEqual(["starting", "idle"]);
  expect(c.done).toHaveBeenCalledWith(false);
  rejectStart(new Error("late failure"));
  await Promise.resolve(); await Promise.resolve();
  expect(c.error).not.toHaveBeenCalled();
});
