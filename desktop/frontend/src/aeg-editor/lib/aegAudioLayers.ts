import type { SharedAssEvent, SharedSubtitleDocument } from "../../subtitles/sharedDocument.ts";
import type { AegInactiveLineMode } from "../aegAudioOptions.ts";
import { parseAegAssTime } from "../aegWorkspace.ts";
import type { AudioVisualState } from "../../audio/types.ts";

export type AegAudioVisualState = AudioVisualState;
const stylePriority: Record<AegAudioVisualState, number> = { normal: 0, inactive: 1, selected: 2, primary: 3 };

export interface AegAudioLayerRange {
  eventID: string;
  start: number;
  end: number;
  state: Exclude<AegAudioVisualState, "normal">;
  comment: boolean;
}

export interface AegAudioLineMarker {
  eventID: string;
  time: number;
  edge: "start" | "end";
  state: Exclude<AegAudioVisualState, "normal">;
  comment: boolean;
}

export interface AegAudioRenderPlan {
  ranges: AegAudioLayerRange[];
  lineMarkers: AegAudioLineMarker[];
  secondMarkers: number[];
  keyframes: number[];
}

function orderedEvents(document: SharedSubtitleDocument): SharedAssEvent[] {
  const byID = new Map(document.events.map(event => [event.id, event]));
  return document.eventOrder.map(id => byID.get(id)).filter((event): event is SharedAssEvent => !!event);
}

function rangeFor(event: SharedAssEvent, override?: { start: number; end: number }) {
  const start = override?.start ?? parseAegAssTime(event.fields.start);
  const end = override?.end ?? parseAegAssTime(event.fields.end);
  return { start: Math.min(start, end), end: Math.max(start, end) };
}

export function aegAudioInactiveEventIDs(
  document: SharedSubtitleDocument,
  activeEventID: string | null,
  selectedEventIDs: ReadonlySet<string>,
  visibleEventIDs: ReadonlySet<string>,
  mode: AegInactiveLineMode,
  includeComments: boolean,
): ReadonlySet<string> {
  if (mode === "none") return new Set();
  const events = orderedEvents(document).filter(event => visibleEventIDs.has(event.id));
  const canShow = (event: SharedAssEvent) => includeComments || event.kind === "Dialogue";
  const isInactive = (event: SharedAssEvent) => event.id !== activeEventID && !selectedEventIDs.has(event.id);
  if (mode === "all") {
    return new Set(events.filter(event => canShow(event) && isInactive(event)).map(event => event.id));
  }

  const activeIndex = events.findIndex(event => event.id === activeEventID);
  if (activeIndex < 0) return new Set();
  // Aeg resolves the neighbours before rejecting selected lines.
  const previous = events.slice(0, activeIndex).findLast(canShow);
  const next = mode === "previous-and-next" ? events.slice(activeIndex + 1).find(canShow) : undefined;
  const ids = new Set<string>();
  if (previous && isInactive(previous)) ids.add(previous.id);
  if (next && isInactive(next)) ids.add(next.id);
  return ids;
}

interface AegAudioRenderOptions {
  visible: { start: number; end: number };
  keyframes: readonly number[];
  inactiveEventIDs: ReadonlySet<string>;
  karaokeMode: boolean;
  showSeconds: boolean;
  activeDraft?: { start: number; end: number };
  draftByEventID?: ReadonlyMap<string, { start: number; end: number }>;
}

export function buildAegAudioRenderPlan(
  document: SharedSubtitleDocument,
  activeEventID: string | null,
  selectedEventIDs: ReadonlySet<string>,
  { visible, keyframes, inactiveEventIDs, karaokeMode, showSeconds, activeDraft, draftByEventID }: AegAudioRenderOptions,
): AegAudioRenderPlan {
  const ranges: AegAudioLayerRange[] = [];
  const lineMarkers: AegAudioLineMarker[] = [];

  for (const event of orderedEvents(document)) {
    let state: AegAudioLayerRange["state"] | null = null;
    if (event.id === activeEventID) state = "primary";
    else if (!karaokeMode && selectedEventIDs.has(event.id)) state = "selected";
    else if (!karaokeMode && inactiveEventIDs.has(event.id)) state = "inactive";
    if (!state) continue;

    const draft = draftByEventID?.get(event.id) ?? (event.id === activeEventID ? activeDraft : undefined);
    const range = rangeFor(event, draft);
    const start = Math.max(visible.start, range.start);
    const end = Math.min(visible.end, range.end);
    if (end > start) ranges.push({ eventID: event.id, start, end, state, comment: event.kind === "Comment" });
    if (range.start >= visible.start && range.start <= visible.end) {
      lineMarkers.push({ eventID: event.id, time: range.start, edge: "start", state, comment: event.kind === "Comment" });
    }
    if (range.end >= visible.start && range.end <= visible.end) {
      lineMarkers.push({ eventID: event.id, time: range.end, edge: "end", state, comment: event.kind === "Comment" });
    }
  }

  lineMarkers.sort((left, right) => left.time - right.time || stylePriority[left.state] - stylePriority[right.state]);

  const visibleKeyframes = [...new Set(keyframes.filter(Number.isFinite))]
    .filter(time => time >= visible.start && time <= visible.end)
    .sort((left, right) => left - right);

  const secondMarkers: number[] = [];
  if (!karaokeMode && showSeconds) {
    for (let time = Math.ceil(visible.start); time < visible.end; time += 1) secondMarkers.push(time);
  }
  return { ranges, lineMarkers, secondMarkers, keyframes: visibleKeyframes };
}

/** Keep playback ticks out of the memoized base-layer plan so animation does not repaint the spectrum. */
export function aegAudioVisiblePlayhead(time: number, visible: { start: number; end: number }): number | null {
  return Number.isFinite(time) && time >= visible.start && time <= visible.end ? time : null;
}

/** Match AudioStyleRangeMerger: Primary overrides Selected, which overrides Inactive. */
export function aegAudioVisualStateAt(ranges: readonly AegAudioLayerRange[], time: number): AegAudioVisualState {
  let state: AegAudioVisualState = "normal";
  for (const range of ranges) {
    if (time >= range.start && time < range.end && stylePriority[range.state] > stylePriority[state]) state = range.state;
  }
  return state;
}
