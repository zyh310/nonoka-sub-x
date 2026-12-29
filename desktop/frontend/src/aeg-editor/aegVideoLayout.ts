import { aegPlayResOf, parseAssFile } from "../subtitles/ass/file.ts";

export interface AegVideoSize {
  width: number;
  height: number;
}

export interface AegPlayRes {
  x: number;
  y: number;
}

/** Apply AssFile::GetResolution's pinned Aegisub 3.4.2 Script Info fallback. */
export function aegPlayResFromScriptInfo(scriptInfo: string): AegPlayRes {
  return aegPlayResOf(parseAssFile(scriptInfo).info);
}

export function aegVideoSizeAtZoom(source: AegVideoSize, zoom: number): AegVideoSize {
  return { width: source.width * zoom, height: source.height * zoom };
}

/** Share the fixed 12.5-point zoom step across commands and wheel input. */
export function aegVideoZoomBySteps(zoom: number, steps: number): number {
  return Math.max(0.125, zoom + steps * 0.125);
}

/** Keep FrameMain::OnVideoOpen's one-step initial reduction for large sources. */
export function aegInitialVideoZoom(source: AegVideoSize, zoom: number, window: AegVideoSize): number {
  if (source.width <= 0 || source.height <= 0 || window.width <= 0 || window.height <= 0) return zoom;
  if (source.width * 3 * zoom > window.width * 4 || source.height * 4 * zoom > window.height * 6) {
    return Math.max(0.125, zoom * 0.25);
  }
  if (source.width * 3 * zoom > window.width * 2 || source.height * 4 * zoom > window.height * 3) {
    return Math.max(0.125, zoom * 0.5);
  }
  return zoom;
}

/** Convert physical wheel ticks when supplied, with a pixel/line fallback for synthetic input. */
export function aegVideoWheelSteps(
  deltaY: number, deltaMode: number, remainder: number, wheelDeltaY?: number, devicePixelRatio = 1,
) {
  const hasPhysicalWheelDelta = wheelDeltaY !== undefined && Number.isFinite(wheelDeltaY) && wheelDeltaY !== 0;
  const pixelScale = Number.isFinite(devicePixelRatio) && devicePixelRatio > 0 ? devicePixelRatio : 1;
  const notchDelta = hasPhysicalWheelDelta
    ? -wheelDeltaY * pixelScale / 120
    : deltaMode === 1 ? deltaY / 3
      : deltaMode === 2 ? deltaY : deltaY / 100;
  let total = notchDelta + remainder;
  // Blink stores the CSS-pixel wheel delta as an integer, which can lose a fraction of a physical tick at non-integral DPI.
  if (hasPhysicalWheelDelta) {
    const nearestTick = Math.round(total);
    if (Math.abs(total - nearestTick) * 120 <= pixelScale) total = nearestTick;
  }
  const steps = Math.trunc(total);
  return { steps, remainder: total - steps };
}

export function aegVideoPointToPlayRes(
  point: { x: number; y: number }, source: AegVideoSize, playRes: AegPlayRes,
): { x: number; y: number } {
  if (source.width <= 0 || source.height <= 0) return point;
  return { x: point.x * playRes.x / source.width, y: point.y * playRes.y / source.height };
}
