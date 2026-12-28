import assert from "node:assert/strict";
import test from "node:test";
import { desktopWindows } from "../src/bridge/windows.ts";
import { documents } from "../src/bridge/documents.ts";
import { configureAegSession, beginDocumentLoad, setLoadedDocument, backHome } from "../src/aeg-editor/session.ts";
import { beforeOpeningBackup, cancelClose, discardAndClose, requestAegClose } from "../src/aeg-editor/lib/closeFlow.ts";
import { applyAegEventTextEdit } from "../src/aeg-editor/aegEventFields.ts";
import { documentState } from "../src/aeg-editor/lib/boot.ts";
import { docStore } from "../src/aeg-editor/store/docStore.ts";
import { doSave, markBackupDraft, markDirty, manualSave, resetSaveSession, setLoadedState, startAutosave } from "../src/aeg-editor/store/saveStore.ts";
import { prepareAegDirectAssImport } from "../src/aeg-editor/aegDocumentFormat.ts";
import { importAssDocument } from "../src/subtitles/sharedDocument.ts";
import { editableAegRows } from "../src/subtitles/aegNnk.ts";

function fixture(id, text = "原稿", rev = 1) {
  const source = importAssDocument([
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    `Dialogue: 0,0:00:01.00,0:00:02.00,CN,,0,0,0,,${text}`, "",
  ].join("\n"));
  const event = source.events[0];
  const prepared = prepareAegDirectAssImport(source, [{
    t0: 1, t1: 2, ja: "", zh: text, spk: "", ass_event_ids: { zh: event.id },
  }]);
  return { schema: 1, video_id: id, document_id: id, rev, title: id,
    subtitles: prepared.rows, tracks: [], styles: prepared.styles, aeg_document: prepared.aegDocument };
}

function load(document) {
  configureAegSession({ media: { id: document.video_id }, documentID: document.document_id, theme: "light",
    onClose() {}, onSaved() {}, toggleTheme() {} });
  const identity = beginDocumentLoad();
  resetSaveSession();
  docStore.set(documentState(document, document.video_id));
  assert.equal(setLoadedDocument(document, true, identity), true);
  setLoadedState();
}

function intervals(t) {
  const scheduled = new Map();
  let next = 0;
  t.mock.method(globalThis, "setInterval", (callback, ms) => {
    const id = ++next;
    scheduled.set(id, { callback, ms });
    return id;
  });
  t.mock.method(globalThis, "clearInterval", id => scheduled.delete(id));
  return scheduled;
}

const settle = () => new Promise(resolve => setImmediate(resolve));

function edit(text) {
  const document = docStore.get().assDocument;
  applyAegEventTextEdit(document, [document.events[0].id], text);
  markDirty();
}

test("Aeg autosave uses the ordinary save path and skips clean, saving and conflicted drafts", async t => {
  const timers = intervals(t);
  const save = documents.save;
  t.after(() => { documents.save = save; });
  let current = fixture("media");
  const history = [];
  const pending = Promise.withResolvers();
  let calls = 0;
  documents.save = async (id, payload) => {
    assert.equal(id, "media");
    assert.equal(payload.rev, current.rev);
    calls++;
    await pending.promise;
    history.push(structuredClone(current));
    current = { ...structuredClone(payload), rev: payload.rev + 1 };
    return current;
  };
  load(current);
  const stop = startAutosave();
  t.after(stop);
  const [{ callback, ms }] = timers.values();
  assert.equal(ms, 300000);
  callback();
  assert.equal(calls, 0);
  edit("修改");
  callback();
  callback();
  assert.equal(calls, 1);
  pending.resolve();
  await settle();
  assert.equal(history[0].subtitles[0].zh, "原稿");
  assert.equal(editableAegRows(current).subtitles[0].zh, "修改");
  callback();
  assert.equal(calls, 1);

  documents.save = async () => { calls++; throw new Error("revision conflict"); };
  edit("冲突");
  callback();
  await settle();
  callback();
  assert.equal(calls, 2);
  assert.equal((await manualSave()).kind, "conflict");
});

test("old timer callbacks and cleanup cannot affect a switched or closed Aeg session", async t => {
  const timers = intervals(t);
  const save = documents.save;
  let calls = [];
  documents.save = async (id, payload) => { calls.push(id); return { ...payload, rev: payload.rev + 1 }; };
  t.after(() => { documents.save = save; });
  load(fixture("first"));
  const stopFirst = startAutosave(300000);
  const first = [...timers.values()][0].callback;
  load(fixture("second"));
  markDirty();
  first();
  await settle();
  assert.deepEqual(calls, []);
  const stopSecond = startAutosave(300000);
  const second = [...timers.values()][0].callback;
  stopFirst();
  assert.equal(timers.size, 1);
  second();
  await settle();
  assert.deepEqual(calls, ["second"]);
  markDirty();
  backHome();
  second();
  await settle();
  assert.deepEqual(calls, ["second"]);
  stopSecond();
  assert.equal(timers.size, 0);
});

test("a backup of the same document remains manual until explicitly saved", async t => {
  const timers = intervals(t);
  const save = documents.save;
  let calls = 0;
  documents.save = async (_, payload) => { calls++; return { ...payload, rev: payload.rev + 1 }; };
  t.after(() => { documents.save = save; });
  const current = fixture("media");
  const draft = fixture("media", "历史稿", 1);
  load(draft);
  setLoadedDocument(current);
  markBackupDraft(current, draft, () => documentState(current, "media"));
  const stop = startAutosave(300000);
  t.after(stop);
  const [{ callback }] = timers.values();
  callback();
  await settle();
  assert.equal(calls, 0);
  assert.equal((await manualSave()).kind, "saved");
  assert.equal(calls, 1);
  assert.equal((await doSave()).kind, "unchanged");
});

test("discarding before opening a backup cannot autosave the discarded draft while opening", async t => {
  const timers = intervals(t);
  const save = documents.save;
  let calls = 0;
  documents.save = async (_, payload) => { calls++; return { ...payload, rev: payload.rev + 1 }; };
  t.after(() => { documents.save = save; });
  load(fixture("media"));
  const stop = startAutosave();
  t.after(stop);
  const [{ callback }] = timers.values();
  edit("放弃的修改");
  let resume;
  beforeOpeningBackup(resumeAutosave => { resume = resumeAutosave; });
  callback();
  await settle();
  assert.equal(calls, 0);
  discardAndClose();
  callback();
  await settle();
  assert.equal(calls, 0);
  assert.equal(typeof resume, "function");
  // A failed backup open leaves the original editor usable.
  resume();
  callback();
  await settle();
  assert.equal(calls, 1);
});

test("closing and cancelling keep the draft untouched until the user decides", async t => {
  const timers = intervals(t);
  const save = documents.save;
  const cancelQuit = desktopWindows.cancelQuit;
  let calls = 0;
  documents.save = async (_, payload) => { calls++; return { ...payload, rev: payload.rev + 1 }; };
  desktopWindows.cancelQuit = async () => {};
  t.after(() => { documents.save = save; desktopWindows.cancelQuit = cancelQuit; });
  load(fixture("media"));
  const stop = startAutosave();
  t.after(stop);
  const [{ callback }] = timers.values();
  edit("未保存");
  requestAegClose();
  callback();
  await settle();
  assert.equal(calls, 0);
  cancelClose();
  callback();
  await settle();
  assert.equal(calls, 1);
  edit("放弃");
  requestAegClose();
  callback();
  discardAndClose();
  callback();
  await settle();
  assert.equal(calls, 1);
});

test("a failed backup open cannot resume autosave during a later close prompt", async t => {
  const timers = intervals(t);
  const save = documents.save;
  const cancelQuit = desktopWindows.cancelQuit;
  let calls = 0;
  documents.save = async (_, payload) => { calls++; return { ...payload, rev: payload.rev + 1 }; };
  desktopWindows.cancelQuit = async () => {};
  t.after(() => { documents.save = save; desktopWindows.cancelQuit = cancelQuit; });
  load(fixture("media"));
  const stop = startAutosave();
  t.after(stop);
  const [{ callback }] = timers.values();
  edit("未保存");
  let resumeBackup;
  beforeOpeningBackup(resume => { resumeBackup = resume; });
  discardAndClose();
  requestAegClose();
  resumeBackup();
  callback();
  await settle();
  assert.equal(calls, 0);
  cancelClose();
  callback();
  await settle();
  assert.equal(calls, 1);
});
