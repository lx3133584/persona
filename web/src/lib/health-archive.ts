// Old conversations in this reserved space can only open in the read-only transcript viewer.
export const HEALTH_TRACK = "health";

export function healthReadOnly(slug: string): boolean {
  return slug === HEALTH_TRACK;
}
