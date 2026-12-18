// Capabilities the Web client can use when an older host embeds it.
// The HTML sandbox is checked independently at the rendering boundary.
export interface DesktopNotification {
  readonly title: string;
  readonly body: string;
  readonly tag: string;
  /** Existing BASE-prefixed SPA path, never a complete remote URL. */
  readonly route: string;
  readonly silent?: boolean;
  readonly ix?: string;
}

export interface DesktopPresence {
  readonly active: boolean;
  readonly notifies: boolean;
}

/** A call ringing in the page (#21403): its id, what the notification says and its buttons' words, in the user's
 *  language. */
export interface DesktopRing {
  readonly id: string;
  readonly title: string;
  readonly body: string;
  readonly answer: string;
  readonly decline: string;
}

/** What the person did with a ringing call's notification: its Answer or Decline, or a click on it (open). */
export type DesktopRingAction = "answer" | "decline" | "open";

/** Window frame state for the macOS unified titlebar (#16607). */
export interface DesktopWindowChrome {
  readonly unifiedTitlebar: boolean;
  readonly fullScreen: boolean;
  readonly focused: boolean;
}

/** Optional macOS window surface style synced with Settings › Advanced › Appearance. */
export type DesktopSurfaceStyle = "default" | "liquid-glass";

/** Web theme for older macOS hosts (#16776). */
export type DesktopThemeSource = "system" | "light" | "dark";

export type DesktopDictationErrorCode = "not-allowed" | "speech-denied" | "audio-capture" | "unavailable" | "failed";
export type DesktopDictationEvent =
  | { readonly type: "ready" }
  | { readonly type: "level"; readonly rms: number }
  | { readonly type: "transcript"; readonly text: string; readonly final: boolean }
  | { readonly type: "done"; readonly text: string }
  | { readonly type: "error"; readonly code: DesktopDictationErrorCode; readonly message?: string };

/** On-device meeting transcription error codes emitted by the macOS native helper. */
export type DesktopMeetingTranscriptionErrorCode =
  | "not-allowed"
  | "speech-denied"
  | "audio-capture"
  | "model-unavailable"
  | "unavailable"
  | "failed";

/** Streaming events from the macOS on-device meeting transcription helper (seconds relative to recording start). */
export type DesktopMeetingTranscriptionEvent =
  | { readonly type: "ready" }
  | { readonly type: "level"; readonly rms: number }
  | { readonly type: "interim"; readonly start: number; readonly end: number; readonly text: string }
  | { readonly type: "line"; readonly start: number; readonly end: number; readonly text: string }
  | { readonly type: "error"; readonly code: DesktopMeetingTranscriptionErrorCode; readonly message?: string }
  | { readonly type: "ended" };

export interface DesktopBridge {
  dictationSupported?(): boolean;
  startDictation?(options?: { readonly lang?: string }): Promise<{ readonly ok: boolean; readonly error?: DesktopDictationErrorCode }>;
  stopDictation?(): void;
  cancelDictation?(): void;
  onDictationEvent?(callback: (event: DesktopDictationEvent) => void): () => void;
  /** On-device meeting transcription helper on macOS; absent in older shells and non-macOS builds. */
  meetingTranscribeSupported?(): boolean;
  startMeetingTranscription?(options?: { readonly lang?: string }): Promise<{ readonly ok: boolean; readonly error?: DesktopMeetingTranscriptionErrorCode }>;
  pauseMeetingTranscription?(paused: boolean): void;
  stopMeetingTranscription?(): void;
  cancelMeetingTranscription?(): void;
  onMeetingTranscriptionEvent?(callback: (event: DesktopMeetingTranscriptionEvent) => void): () => void;
  readonly version: 1;
  readonly platform: string;
  readonly deviceName: string;
  notificationPermission(): string;
  setBadge(count: number): void;
  /** false keeps the existing browser notification fallback. */
  notify(notification: DesktopNotification): boolean;
  closeNotification(tag: string): void;
  clearNotifications(): void;
  onOpenNotification(callback: (route: string) => void): () => void;
  desktopPresence(): DesktopPresence;
  onPresenceChange(callback: (presence: DesktopPresence) => void): () => void;
  /** Clear any account details a previous Web version left in the native overlay. */
  setIslandState?(state: { needsYou: 0; working: 0; unread: 0; rows: []; summary: "" }): void;
  /** Developing Persona (#9675): the shell records its main process while the page's switch is on; off deletes what it
   *  kept. Absent in shells before it. */
  setDevDiagnostics?(on: boolean): Promise<{ on: boolean }>;
  /** What the shell kept, as JSON lines of code-chosen words and numbers, and how many crash dumps it has kept on this
   *  computer since (counted, never read). */
  readDevDiagnostics?(): Promise<{ lines: string[]; crashDumps: number }>;
  /** Unified macOS titlebar window state (#16607); absent in older shells. */
  windowChrome?(): DesktopWindowChrome;
  onWindowChromeChange?(callback: (chrome: DesktopWindowChrome) => void): () => void;
  /** Syncs the optional macOS Liquid Glass vibrancy with Settings › Advanced › Appearance (#16607). */
  setSurfaceStyle?(style: DesktopSurfaceStyle): void;
  /** Keeps the host window background in sync with the Web theme (#16776). */
  setThemeSource?(theme: DesktopThemeSource): void;
  /** The app shares the screen with the page's getDisplayMedia (#21411), and whether the system's sound comes with it
   *  (Windows; macOS gives the picture only). Absent in shells before it, which share nothing. */
  displayCapture?(): { readonly sound: boolean };
  /** A call rings (#21403): a notification with Answer and Decline, the Dock bouncing (the taskbar flashing on Windows),
   *  and the window shown in front without taking the keyboard. Absent in shells before it. */
  ring?(ring: DesktopRing): void;
  /** The call `id` stopped ringing (answered here or elsewhere, declined, missed): its notification and bounce go. */
  stopRing?(id: string): void;
  /** What the person did with a ringing call's notification, for the page to answer or decline as its own buttons do. */
  onRingAction?(callback: (id: string, action: DesktopRingAction) => void): () => void;
}

declare global {
  interface Window { readonly personaDesktop?: DesktopBridge }
}
