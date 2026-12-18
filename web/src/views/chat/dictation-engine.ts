import type { DesktopBridge } from "../../lib/desktop-types";
import { getDictationConfig, hubDictationAvailable } from "../../lib/dictation-config";
import { HubDictationSession } from "./dictation-hub";
export type DictationPhase = "idle" | "starting" | "listening" | "finishing";
type Recognition = {
  lang: string; continuous: boolean; interimResults: boolean;
  onstart: (() => void) | null; onend: (() => void) | null;
  onresult: ((event: { results: SpeechRecognitionResultList }) => void) | null;
  onerror: ((event: { error: string }) => void) | null;
  onspeechstart: (() => void) | null; onspeechend: (() => void) | null;
  start(): void; stop(): void; abort(): void;
};
type RecognizerWindow = Window & { SpeechRecognition?: new () => Recognition; webkitSpeechRecognition?: new () => Recognition };
const desktopSupport = new WeakMap<object, boolean>();
function desktopDictationSupported(bridge: NonNullable<Window["personaDesktop"]>): boolean {
  const cached = desktopSupport.get(bridge);
  if (cached !== undefined) return cached;
  const supported = bridge.dictationSupported?.() === true;
  desktopSupport.set(bridge, supported);
  return supported;
}
export function dictationAvailable(): boolean {
  if (hubDictationAvailable()) return true;
  if (window.personaDesktop) return desktopDictationSupported(window.personaDesktop);
  const w = window as RecognizerWindow;
  return window.isSecureContext === true && !!(w.SpeechRecognition || w.webkitSpeechRecognition);
}
export function normalizeLanguage(lang: string): string {
  return lang.replace(/^zh-Hans\b/i, "zh-CN").replace(/^zh-Hant\b/i, "zh-TW") || navigator.language;
}
export function joinTranscript(a: string, b: string): string {
  if (!a) return b;
  if (!b) return a;
  return a + (/[a-z0-9]$/i.test(a) && /^[a-z0-9]/i.test(b) ? " " : "") + b;
}
export class DictationEngine {
  private phase: DictationPhase = "idle";
  private recognizer: Recognition | null = null;
  private unsubscribe: (() => void) | undefined;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private committed = "";
  private final = "";
  private interim = "";
  private restarts = 0;
  private runStarted = 0;
  private hub: HubDictationSession | undefined;
  private hasHubText = false;
  constructor(private readonly callbacks: { phase: (p: DictationPhase) => void; text: (s: string) => void; error: (e: string) => void; level: (n: number) => void; done: (cancelled: boolean) => void; backend?: (backend: "hub" | "native" | "browser") => void }) {}
  private setPhase(p: DictationPhase) { this.phase = p; this.callbacks.phase(p); }
  private text() { return joinTranscript(this.committed, joinTranscript(this.final, this.interim)); }
  private publish() { this.callbacks.text(this.text()); }
  start() {
    if (this.phase !== "idle") return;
    this.setPhase("starting");
    const config = getDictationConfig();
    if (config.mode === "hub" || (config.mode === "auto" && hubDictationAvailable())) {
      if (!hubDictationAvailable()) { this.fail("unavailable"); return; }
      this.callbacks.backend?.("hub");
      const hub = new HubDictationSession({
        ready: () => { if (this.hub === hub && this.phase === "starting") this.setPhase("listening"); },
        text: text => { if (this.hub === hub) { this.hasHubText ||= !!text; this.callbacks.text(text); } },
        level: level => { if (this.hub === hub) this.callbacks.level(level); },
        error: code => {
          if (this.hub !== hub) return;
          this.hub = undefined;
          const fallback = config.mode === "auto" && !this.hasHubText && !["not-allowed", "audio-capture", "service-not-allowed"].includes(code);
          if (fallback && this.deviceAvailable() && this.phase !== "finishing") { this.setPhase("starting"); this.startDevice(); }
          else this.fail(code);
        },
        done: () => { if (this.hub === hub) { this.hub = undefined; this.finish(false); } },
      });
      this.hub = hub; void hub.start(); return;
    }
    this.startDevice();
  }
  private deviceAvailable(): boolean {
    if (window.personaDesktop) return desktopDictationSupported(window.personaDesktop);
    const w = window as RecognizerWindow;
    return window.isSecureContext === true && !!(w.SpeechRecognition || w.webkitSpeechRecognition);
  }
  private startDevice() {
    const bridge = window.personaDesktop as DesktopBridge | undefined;
    if (bridge) {
      this.callbacks.backend?.("native");
      if (!bridge.startDictation || !bridge.onDictationEvent) { this.fail("unavailable"); return; }
      this.unsubscribe = bridge.onDictationEvent(event => {
        if (this.phase === "idle") return;
        if (event.type === "ready") { if (this.phase === "starting") this.setPhase("listening"); }
        else if (event.type === "level") this.callbacks.level(event.rms);
        else if (event.type === "transcript") { this.final = event.text; this.interim = ""; this.publish(); }
        else if (event.type === "done") { if (event.text) { this.final = event.text; this.interim = ""; this.publish(); } this.finish(false); }
        else if (event.type === "error") this.fail(event.code);
      });
      void bridge.startDictation({ lang: normalizeLanguage(document.documentElement.lang) }).then(result => { if (!result.ok && this.phase !== "idle") this.fail(result.error ?? "unavailable"); }).catch(() => { if (this.phase !== "idle") this.fail("failed"); });
    } else { this.callbacks.backend?.("browser"); this.startBrowser(); }
  }
  private startBrowser() {
    const w = window as RecognizerWindow;
    const Constructor = w.SpeechRecognition ?? w.webkitSpeechRecognition;
    if (!Constructor) { this.fail("unavailable"); return; }
    const r = new Constructor(); this.recognizer = r;
    r.lang = normalizeLanguage(document.documentElement.lang); r.continuous = true; r.interimResults = true;
    r.onstart = () => { if (this.recognizer === r) { this.runStarted = Date.now(); if (this.phase === "starting") this.setPhase("listening"); } };
    r.onspeechstart = () => this.callbacks.level(0.65);
    r.onspeechend = () => this.callbacks.level(0);
    r.onresult = ({ results }) => {
      if (this.recognizer !== r) return;
      this.final = ""; this.interim = "";
      for (const result of Array.from(results)) {
        if (result.isFinal) this.final += result[0].transcript; else this.interim += result[0].transcript;
      }
      this.publish(); this.callbacks.level(0.65);
    };
    r.onerror = ({ error }) => {
      if (this.recognizer !== r) return;
      if (error === "no-speech") { this.restart(r); return; }
      if (error === "aborted") { this.finish(false); return; }
      this.fail(error);
    };
    r.onend = () => { if (this.recognizer === r) { if (this.phase === "finishing") this.finish(false); else this.restart(r); } };
    try { r.start(); } catch { this.fail("failed"); }
  }
  private detach(r: Recognition) { r.onstart = r.onend = r.onspeechstart = r.onspeechend = null; r.onresult = r.onerror = null; }
  private restart(r: Recognition) {
    if (this.recognizer !== r) return;
    this.detach(r); this.recognizer = null;
    try { r.abort(); } catch { /* Already ended. */ }
    this.committed = this.text(); this.final = ""; this.interim = "";
    if (this.phase !== "listening" || this.restarts++ >= 8 || (this.runStarted && Date.now() - this.runStarted < 250 && this.restarts > 1)) { this.finish(false); return; }
    this.timer = setTimeout(() => { this.timer = undefined; if (this.phase === "listening") this.startBrowser(); }, 120);
  }
  stop() {
    if (this.phase === "idle" || this.phase === "finishing") return;
    if (this.hub) { this.setPhase("finishing"); this.hub.stop(); return; }
    if (this.phase === "starting") { this.finish(false); return; }
    if (this.timer) clearTimeout(this.timer);
    this.timer = undefined;
    this.setPhase("finishing");
    this.timer = setTimeout(() => this.finish(false), 1200);
    if (window.personaDesktop) window.personaDesktop.stopDictation?.();
    else if (this.recognizer) { try { this.recognizer.stop(); } catch { this.finish(false); } }
    else this.finish(false);
  }
  cancel() { if (this.phase !== "idle") this.finish(true); }
  dispose() {
    this.hub?.dispose(); this.hub = undefined;
    if (this.timer) clearTimeout(this.timer);
    if (this.recognizer) { const r = this.recognizer; this.recognizer = null; this.detach(r); try { r.abort(); } catch { /* Already ended. */ } }
    window.personaDesktop?.cancelDictation?.();
    this.unsubscribe?.(); this.unsubscribe = undefined; this.phase = "idle";
  }
  private fail(error: string) { if (!["no-speech", "aborted"].includes(error)) this.callbacks.error(error); this.finish(false); }
  private finish(cancelled: boolean) {
    if (this.phase === "idle") return;
    if (this.timer) clearTimeout(this.timer);
    this.timer = undefined;
    this.hub?.cancel(); this.hub = undefined;
    if (this.recognizer) { const r = this.recognizer; this.recognizer = null; this.detach(r); try { r.abort(); } catch { /* Already ended. */ } }
    if (window.personaDesktop) window.personaDesktop.cancelDictation?.();
    this.unsubscribe?.(); this.unsubscribe = undefined;
    this.setPhase("idle"); this.callbacks.done(cancelled);
  }
}
