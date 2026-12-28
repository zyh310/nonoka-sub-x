import assert from "node:assert/strict";
import test from "node:test";
import { importAssDocument } from "../src/subtitles/sharedDocument.ts";
import { aegAudioInactiveEventIDs, buildAegAudioRenderPlan } from "../src/aeg-editor/lib/aegAudioLayers.ts";
import {
  applyAegAudioDraft, beginAegAudioPointerGesture, createAegAudioWorkspace, setAegAudioEditingRange,
} from "../src/aeg-editor/aegWorkspace.ts";

function timingFixture() {
  const document = importAssDocument(`[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.10,0:00:00.40,Default,,0,0,0,,far
Dialogue: 0,0:00:01.00,0:00:01.70,Default,,0,0,0,,previous
Comment: 0,0:00:01.00,0:00:01.70,Default,,0,0,0,,comment before
Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,active
Comment: 0,0:00:00.40,0:00:01.40,Default,,0,0,0,,comment after
Dialogue: 0,0:00:00.60,0:00:01.70,Default,,0,0,0,,next`);
  return { document, ids: document.events.map(event => event.id) };
}

test("非活动邻居按 ASS 次序查找，注释筛选先于查找，已选行排除晚于查找", () => {
  const { document, ids: [far, previous, before, active, after, next] } = timingFixture();
  const selection = new Set([active]);
  const visible = new Set(document.eventOrder);
  // The array's storage order and the neighbours' times differ from the ASS file order.
  document.events.reverse();
  const inactive = (mode, comments, activeID = active) =>
    [...aegAudioInactiveEventIDs(document, activeID, selection, visible, mode, comments)];

  assert.deepEqual(inactive("none", true), []);
  assert.deepEqual(inactive("previous", false), [previous]);
  assert.deepEqual(inactive("previous-and-next", false), [previous, next]);
  assert.deepEqual(inactive("previous-and-next", true), [before, after]);
  assert.deepEqual(inactive("all", false), [far, previous, next]);
  assert.deepEqual(inactive("all", true), [far, previous, before, after, next]);
  assert.deepEqual(inactive("previous", true, far), []);
  assert.deepEqual(inactive("previous-and-next", true, null), []);
  selection.add(previous);
  assert.deepEqual(inactive("previous-and-next", false), [next]);
  visible.delete(before);
  selection.delete(previous);
  assert.deepEqual(inactive("previous-and-next", true), [previous, after], "隐藏的行不遮住上一条可见邻居");
});

test("绘制保留活动和选中的注释；卡拉 OK 控制器没有非活动行或秒线", () => {
  const { document, ids: [, previous, before, active, after] } = timingFixture();
  const selection = new Set([active, after]);
  const options = {
    visible: { start: 0.4, end: 2 }, keyframes: [0.3, 1.5, 2, 2.1],
    inactiveEventIDs: new Set([previous, before]), karaokeMode: false, showSeconds: true,
  };
  const dialogue = buildAegAudioRenderPlan(document, active, selection, options);
  assert.deepEqual(dialogue.secondMarkers, [1]);
  assert.deepEqual(dialogue.keyframes, [1.5, 2]);
  assert.deepEqual(new Map(dialogue.ranges.map(line => [line.eventID, [line.state, line.comment]])), new Map([
    [previous, ["inactive", false]], [before, ["inactive", true]], [active, ["primary", false]], [after, ["selected", true]],
  ]));
  assert.equal(dialogue.lineMarkers.filter(marker => marker.time === 1).at(-1)?.eventID, active);
  const off = buildAegAudioRenderPlan(document, active, selection, {
    ...options, inactiveEventIDs: new Set(), showSeconds: false, keyframes: [],
  });
  assert.deepEqual(off.secondMarkers, []);
  assert.deepEqual(off.keyframes, []);
  assert.deepEqual(off.ranges.map(line => line.eventID), [active, after]);
  const karaoke = buildAegAudioRenderPlan(document, active, selection, { ...options, karaokeMode: true });
  assert.deepEqual(karaoke.ranges.map(line => line.eventID), [active]);
  assert.deepEqual(karaoke.secondMarkers, []);
  assert.deepEqual(karaoke.keyframes, [1.5, 2]);
});

test("Ctrl 定时只提交设置允许的同位边界，并保留注释类型", () => {
  const { document, ids: [, previous, before, active] } = timingFixture();
  const selection = new Set([active]);
  const state = createAegAudioWorkspace(document, active);
  const drag = beginAegAudioPointerGesture(document, state, {
    button: "left", time: 1.05, hitDistance: 0.08, selectedEventIDs: selection, ctrlKey: true,
    inactiveEventIDs: aegAudioInactiveEventIDs(document, active, selection, new Set(document.eventOrder), "previous", true),
    snapEnabled: false,
  });
  assert.deepEqual(new Set(drag.markers.map(marker => marker.eventID)), new Set([active, before]));
  assert.equal(document.events.find(event => event.id === before).fields.start, "0:00:01.00");
  assert.deepEqual(applyAegAudioDraft(document, state).map(event => event.id), [before, active]);
  assert.deepEqual(document.events.filter(event => [previous, before, active].includes(event.id))
    .map(event => [event.kind, event.fields.start]), [
    ["Dialogue", "0:00:01.00"], ["Comment", "0:00:01.05"], ["Dialogue", "0:00:01.05"],
  ]);
});

test("切片左界的零长注释可与同位活动边界共同移动和提交", () => {
  const { document, ids: [, , before, active] } = timingFixture();
  document.events.find(event => event.id === before).fields.end = "0:00:01.00";
  const visible = new Set(document.eventOrder);
  const selection = new Set([active]);
  const state = createAegAudioWorkspace(document, active);
  setAegAudioEditingRange(document, state, { start: 1, end: 2 }, visible);
  const drag = beginAegAudioPointerGesture(document, state, {
    button: "left", time: 1.05, hitDistance: 0.08, selectedEventIDs: selection, ctrlKey: true, snapEnabled: false,
    inactiveEventIDs: aegAudioInactiveEventIDs(document, active, selection, visible, "previous", true),
  });
  assert.deepEqual(drag.markers.filter(marker => marker.eventID === before).map(marker => marker.edge), ["start", "end"]);
  assert.deepEqual(applyAegAudioDraft(document, state).map(event => [event.fields.start, event.fields.end]), [
    ["0:00:01.05", "0:00:01.05"], ["0:00:01.05", "0:00:02.00"],
  ]);
});
