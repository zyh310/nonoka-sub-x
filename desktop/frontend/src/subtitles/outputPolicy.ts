import type { SubtitleImportRole } from "./types.ts";

/** Retain the source identity IDs recorded for an original-role import. */
export function originalSourceEventIDsForRole(
  role: SubtitleImportRole | undefined,
  events: readonly { id: string }[],
): string[] {
  return role === "original" ? events.map(event => event.id) : [];
}

export function packOutputLane(lane: { hidden: boolean; style: string | null; output?: boolean }) {
  const packed: { hidden: boolean; style: string | null; output?: boolean } = {
    hidden: !!lane.hidden,
    style: lane.style || null,
  };
  // Keep legacy metadata exactly as stored. The field no longer controls output.
  if (lane.output !== undefined) packed.output = lane.output;
  return packed;
}
