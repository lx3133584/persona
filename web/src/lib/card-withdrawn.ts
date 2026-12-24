// A card its Agent took back before anyone answered it (docs/protocol/protocol.md `interaction_resolved`,
// `withdrawn_reason`), as the cards' history keeps it: closed by nobody, with the Agent's words on why.

/** Why the Agent took the card back, from its resolution in the history; undefined for a card that ended otherwise. */
export function withdrawnReason(r: { dismiss?: unknown; reason?: unknown; message?: unknown } | null | undefined): string | undefined {
  return r?.dismiss === true && r.reason === "withdrawn" && typeof r.message === "string" && r.message ? r.message : undefined;
}
