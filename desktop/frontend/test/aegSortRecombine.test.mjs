import assert from "node:assert/strict";
import test from "node:test";
import { importAssDocument, exportAssDocument } from "../src/subtitles/sharedDocument.ts";
import { createAegGridState } from "../src/aeg-editor/aegGrid.ts";
import { applyAegLineEdit, canRunAegLineEdit } from "../src/aeg-editor/aegLineEdits.ts";
import { aegGridStateFor, retainAegGridStateForDocument } from "../src/aeg-editor/aegGrid.ts";
import { aegSourceReferenceForSegment } from "../src/aeg-editor/aegSourceReference.ts";
import { saveAegDocumentExtension, serializeAegSharedSegment } from "../src/aeg-editor/aegDocumentFormat.ts";
import { openAegForNnk } from "../src/subtitles/aegNnk.ts";

function fixture(rows) {
  const text = "[Script Info]\nTitle: test\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n"
    + rows.map(([start, end, text, layer = 0, style = "Default", name = "", effect = ""]) =>
      "Dialogue: " + [layer, "0:00:" + start + ".00", "0:00:" + end + ".00", style, name, 0, 0, 0, effect, text].join(",") + "\n").join("");
  const document = importAssDocument(text);
  const state = createAegGridState(document);
  return { document, state, ids: [...document.eventOrder] };
}

const texts = document => document.eventOrder.map(id => document.events.find(event => event.id === id).text);
const run = (command, f, arrays = []) => applyAegLineEdit(command, f.document, f.state, arrays);

test("all six sort keys are stable and selected sorting keeps separate global blocks", () => {
  const rows = [
    ["03", "05", "C", 2, "Z", "z", "z"], ["01", "04", "A", 1, "A", "a", "a"],
    ["02", "03", "B", 1, "A", "a", "a"], ["00", "02", "X", 0, "0", "0", "0"],
    ["04", "06", "E", 2, "Z", "z", "z"], ["01", "01", "D", 1, "A", "a", "a"],
  ];
  for (const key of ["start", "end", "style", "actor", "effect", "layer"]) {
    const f = fixture(rows);
    f.state.selectedEventIDs = new Set([f.ids[0], f.ids[1], f.ids[2], f.ids[4], f.ids[5]]);
    const command = "grid/sort/" + key + "/selected";
    assert.equal(canRunAegLineEdit(command, f.document, f.state), true);
    assert.equal(run(command, f).changed, true);
    const expected = key === "start" ? ["A", "B", "C", "X", "D", "E"]
      : key === "end" ? ["B", "A", "C", "X", "D", "E"] : ["A", "B", "C", "X", "D", "E"];
    assert.deepEqual(texts(f.document), expected, key);
    assert.deepEqual([...f.state.selectedEventIDs], [f.ids[0], f.ids[1], f.ids[2], f.ids[4], f.ids[5]]);
    assert.match(exportAssDocument(f.document), /Dialogue: 0,0:00:00\.00,0:00:02\.00,0,0,0,0,0,0,X/);
  }
  const f = fixture(rows);
  f.state.selectedEventIDs = new Set([f.ids[0]]);
  assert.equal(canRunAegLineEdit("grid/sort/start/selected", f.document, f.state), false);
  run("grid/sort/start", f);
  assert.deepEqual(texts(f.document), ["X", "A", "D", "B", "C", "E"]);
});

test("recombine trims, removes duplicates, expands times and strips shared prefixes and suffixes", () => {
  const f = fixture([["00", "02", "  one "], ["01", "03", "one two"], ["02", "04", "two"], ["03", "05", "two"]]);
  f.state.selectedEventIDs = new Set(f.ids);
  f.state.activeEventID = f.ids[0];
  const result = run("edit/line/recombine", f);
  assert.equal(result.changed, true);
  assert.deepEqual(texts(f.document), ["one", "two"]);
  assert.equal(f.document.events.find(e => e.id === f.ids[3]).fields.end, "0:00:05.00");
  assert.deepEqual([...f.state.selectedEventIDs], [f.ids[0], f.ids[3]]);
});

test("karaoke split replaces only multi-syllable lines and preserves raw tags and normalized times", () => {
  const f = fixture([["01", "05", "{\\k100\\b1}one{\\kf100}two"], ["06", "08", "plain"]]);
  f.state.selectedEventIDs = new Set(f.ids);
  const result = run("edit/line/split/by_karaoke", f);
  assert.equal(result.changed, true);
  assert.deepEqual(texts(f.document), ["{\\b1}one", "two", "plain"]);
  const events = f.document.eventOrder.map(id => f.document.events.find(e => e.id === id));
  assert.deepEqual(events.map(e => [e.fields.start, e.fields.end]), [
    ["0:00:01.00", "0:00:02.00"], ["0:00:02.00", "0:00:05.00"], ["0:00:06.00", "0:00:08.00"],
  ]);
  assert.deepEqual([...f.state.selectedEventIDs].sort(), f.document.eventOrder.slice(0, 2).sort());
});

test("karaoke split preserves the independent original reference and uses one app undo", async t => {
  const [history, docs, commands, edits, projection] = await Promise.all([
    import("../src/aeg-editor/lib/history.ts"), import("../src/aeg-editor/store/docStore.ts"),
    import("../src/aeg-editor/aegCommands.ts"), import("../src/aeg-editor/aegLineEdits.ts"),
    import("../src/aeg-editor/document-adapter.ts"),
  ]);
  const f = fixture([["01", "05", "{\\k100}one{\\k100}two"], ["01", "05", "原文"]]);
  const [translation, original] = f.ids;
  const segment = { id: "linked", t0: 1, t1: 5, ja: "原文", zh: "{\\k100}one{\\k100}two",
    words: [{ word: "原文", start: 1, end: 5 }], k: [{ text: "原文", t0: 1, t1: 5 }],
    ass_event_ids: { ja: original, zh: translation } };
  docs.docStore.set({ assDocument: f.document, segs: [segment], tracks: [] });
  f.state.selectedEventIDs = new Set([translation, original]);
  f.state.activeEventID = translation;
  f.state.selectionAnchorEventID = original;
  retainAegGridStateForDocument(f.document, f.state);
  history.resetHistory();
  const before = exportAssDocument(f.document);
  const revision = history.historyRevision();
  const dispose = edits.registerAegLineEditCommands(f.document, f.state, {
    register: commands.registerAegCommandHandler,
    getSegmentArrays: () => [docs.docStore.get().segs],
    getCaret: () => null, getVideo: () => null, prepare: () => {},
    beforeCommit: () => { history.pushHistory(f.state); return true; },
    afterCommit: result => projection.syncAegDocumentToSharedRows(f.document, result.insertedEventIDs),
  });
  t.after(() => { dispose.forEach(stop => stop()); history.resetHistory(); });
  assert.equal(commands.executeAegCommand("edit/line/split/by_karaoke"), true);
  assert.equal(history.historyRevision(), revision + 1);
  const rows = docs.docStore.get().segs;
  assert.equal(rows.length, 3);
  assert.equal(rows.find(row => row.ass_event_ids?.ja === original)?.ja, "原文");
  assert.deepEqual(rows.find(row => row.ass_event_ids?.ja === original)?.words, [{ word: "原文", start: 1, end: 5 }]);
  assert.deepEqual(rows.find(row => row.ass_event_ids?.ja === original)?.k, [{ text: "原文", t0: 1, t1: 5 }]);
  for (const row of rows.filter(row => row.ass_event_ids?.zh)) {
    assert.equal(row.aeg_source_reference.text, "原文");
    assert.equal(row.ass_event_ids.ja, undefined);
  }
  history.undo();
  assert.equal(exportAssDocument(docs.docStore.get().assDocument), before);
  assert.deepEqual([...aegGridStateFor(docs.docStore.get().assDocument).selectedEventIDs], [translation, original]);
  assert.equal(f.state.activeEventID, translation);
  assert.equal(f.state.selectionAnchorEventID, original);
  assert.deepEqual(docs.docStore.get().segs[0].ass_event_ids, { ja: original, zh: translation });
  history.redo();
  const saved = exportAssDocument(docs.docStore.get().assDocument);
  assert.deepEqual(texts(importAssDocument(saved)), ["one", "two", "原文"]);
  assert.deepEqual([...f.state.selectedEventIDs].sort(), docs.docStore.get().assDocument.eventOrder.slice(0, 2).sort());
});

test("extradata follows each karaoke clone and does not prevent recombination", () => {
  const f = fixture([["01", "05", "{=1}{\\k100}one{\\k100}two"]]);
  f.state.selectedEventIDs = new Set(f.ids);
  run("edit/line/split/by_karaoke", f);
  assert.deepEqual(texts(f.document), ["{=1}one", "{=1}two"]);
  const g = fixture([["01", "02", "{=1}one"], ["02", "03", "{=2}one"]]);
  g.state.selectedEventIDs = new Set(g.ids);
  run("edit/line/recombine", g);
  assert.deepEqual(texts(g.document), ["{=2}one"]);
  assert.equal(g.document.events[0].fields.start, "0:00:01.00");
});

test("recombining equal translations retains both source references", () => {
  const f = fixture([["01", "02", "same"], ["02", "03", "same"]]);
  const segments = f.ids.map((id, index) => ({ id: "s" + index, t0: index + 1, t1: index + 2,
    ja: "Original " + (index + 1), zh: "same", ass_event_ids: { zh: id } }));
  f.state.selectedEventIDs = new Set(f.ids);
  run("edit/line/recombine", f, [segments]);
  assert.equal(aegSourceReferenceForSegment(segments[0], f.document).text, "Original 1 Original 2");
});

test("recombining invalidates changed source timing and retains low confidence on duplicate references", () => {
  const f = fixture([["01", "02", "one"], ["02", "03", "one two"]]);
  const segments = f.ids.map((id, index) => ({ id: "s" + index, t0: index + 1, t1: index + 2,
    ja: index ? "one two" : "one", zh: "", k: [{ text: "old" }], words: ["old"], ass_event_ids: { ja: id } }));
  f.state.selectedEventIDs = new Set(f.ids);
  run("edit/line/recombine", f, [segments]);
  assert.equal(segments[1].k, undefined);
  assert.equal(segments[1].words, undefined);
  const g = fixture([["01", "02", "same"], ["02", "03", "same"]]);
  const translations = g.ids.map((id, index) => ({ id: "s" + index, t0: index + 1, t1: index + 2,
    ja: "same source", zh: "same", low_conf: !!index, ass_event_ids: { zh: id } }));
  g.state.selectedEventIDs = new Set(g.ids);
  run("edit/line/recombine", g, [translations]);
  assert.deepEqual(aegSourceReferenceForSegment(translations[0], g.document), { text: "same source", lowConfidence: true });
});

test("recombining a linked text-only edit cannot overwrite a simultaneous timing expansion", async () => {
  const [docs, projection] = await Promise.all([
    import("../src/aeg-editor/store/docStore.ts"), import("../src/aeg-editor/document-adapter.ts"),
  ]);
  const f = fixture([["01", "02", "one"], ["02", "03", "one"], ["02", "03", " two "]]);
  const segment = { id: "pair", t0: 2, t1: 3, ja: "one", zh: " two ",
    ass_event_ids: { ja: f.ids[1], zh: f.ids[2] } };
  docs.docStore.set({ assDocument: f.document, segs: [segment], tracks: [] });
  f.state.selectedEventIDs = new Set(f.ids);
  const result = run("edit/line/recombine", f, [[segment]]);
  assert.deepEqual(result.timeChangedEventIDs, [f.ids[1]]);
  for (const id of result.changedEventIDs) {
    const event = f.document.events.find(candidate => candidate.id === id);
    projection.syncAegBoundSegment(event, false, false, result.timeChangedEventIDs.includes(id));
  }
  projection.syncAegDocumentToSharedRows(f.document);
  assert.deepEqual(f.document.events.map(event => [event.text, event.fields.start, event.fields.end]), [
    ["one", "0:00:01.00", "0:00:03.00"], ["two", "0:00:01.00", "0:00:03.00"],
  ]);
});

test("recombining combines both timing expansions of a linked pair before shared synchronization", async () => {
  const [docs, projection] = await Promise.all([
    import("../src/aeg-editor/store/docStore.ts"), import("../src/aeg-editor/document-adapter.ts"),
  ]);
  const f = fixture([["01", "02", "one"], ["02", "03", "one"], ["02", "03", "two"], ["03", "04", "two extra"]]);
  const segment = { id: "pair", t0: 2, t1: 3, ja: "one", zh: "two", ass_event_ids: { ja: f.ids[1], zh: f.ids[2] } };
  docs.docStore.set({ assDocument: f.document, segs: [segment], tracks: [] });
  f.state.selectedEventIDs = new Set(f.ids);
  const result = run("edit/line/recombine", f, [[segment]]);
  for (const id of result.changedEventIDs) {
    const event = f.document.events.find(candidate => candidate.id === id);
    projection.syncAegBoundSegment(event, false, false, result.timeChangedEventIDs.includes(id));
  }
  projection.syncAegDocumentToSharedRows(f.document);
  assert.deepEqual([segment.t0, segment.t1], [1, 4]);
  for (const id of [f.ids[1], f.ids[2]]) {
    const event = f.document.events.find(candidate => candidate.id === id);
    assert.deepEqual([event.fields.start, event.fields.end], ["0:00:01.00", "0:00:04.00"]);
  }
});

test("sorted slots preserve formats and raw markers through split and NNK reopen", () => {
  const source = "[Events]\nFormat: Layer, Start, End, Style, Name, Text\n"
    + "Dialogue: 0,0:00:03.00,0:00:04.00,Default,ActorA,A\n; marker\n"
    + "Format: Layer, Start, End, Name, Style, Text\n"
    + "Dialogue: 0,0:00:01.00,0:00:02.00,ActorB,Default,{\\k50}B{\\k50}C\n";
  const document = importAssDocument(source);
  const state = createAegGridState(document);
  applyAegLineEdit("grid/sort/start", document, state, []);
  state.selectedEventIDs = new Set([document.eventOrder[0]]);
  applyAegLineEdit("edit/line/split/by_karaoke", document, state, []);
  const output = exportAssDocument(document);
  assert.ok(output.indexOf("; marker") > output.indexOf("C"));
  assert.ok(output.indexOf("; marker") < output.indexOf(",A\n"));
  const lane = { hidden: false, style: null };
  const edit = { schema: 1, video_id: "test", title: "test", source: "test.ass", fp: null, rev: 0,
    subtitles: [], tracks: [], track_meta: { name: "Default", ja: lane, zh: lane } };
  edit.aeg_document = saveAegDocumentExtension(document, edit);
  edit.subtitles = edit.subtitles.map(serializeAegSharedSegment);
  const opened = openAegForNnk(structuredClone(edit));
  assert.deepEqual(opened.file.events.map(e => [e.fields.style, e.fields.name, e.fields.text]), [
    ["Default", "ActorB", "B"], ["Default", "ActorB", "C"], ["Default", "ActorA", "A"],
  ]);
});
