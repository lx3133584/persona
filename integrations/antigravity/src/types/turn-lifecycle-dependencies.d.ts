declare module "*/map.js" {
  type TurnStep = import("../turn-lifecycle.js").TurnStep;
  export function completedReply(step: TurnStep): step is TurnStep & { content: string };
  /** A completed reply, or the last result of a batch that finished silently: as the last step it may end the turn. */
  export function mayEndTurn(step: TurnStep): boolean;
  /** The step at an index, or the first record behind a silent batch that keeps the turn open; what a /compact leaves does not. */
  export function turnTip(steps: readonly TurnStep[], at: number): TurnStep | undefined;
  /** A silent supervision_finish's successful result, wherever it is in its batch; mayEndTurn judges the batch. */
  export function silentReceipt(step: TurnStep): boolean;
  export function cleanUserText(value: unknown, opts?: { allowFusedTrailing?: boolean; legacyCompat?: boolean }): string;
  export function isCompactCommand(value: string): boolean;
  export function modelWork(step: TurnStep): unknown;
  export function readTranscriptAsync(brainDir: string, full?: boolean, opts?: { priority?: string; cold?: boolean; _parentCtrl?: unknown }): Promise<{ steps: readonly TurnStep[]; compact: boolean }>;
}

declare module "*/media-guard.js" {
  export function inspectImage(data: Buffer): { ok: boolean };
}

declare module "*/runtime-sdk/lib/compat.js" {
  export interface ContextBlock {
    start: number;
    openEnd: number;
    closeAt: number;
    end: number;
    attrs: string;
    name: string;
    closeName: string;
  }
  export function findLeadingContextBlocks(text: string): { blocks: { start: number; end: number; attrs: string }[] };
  export function contextWrapped(text: string): boolean;
  export function findContextBlocks(text: string, strict?: boolean): ContextBlock[];
  export function hasContextKind(attrs: string, targets: readonly string[], firstOnly?: boolean): boolean;
}

declare module "*/background.js" {
  export const nonDaemonShell: unique symbol;
}
