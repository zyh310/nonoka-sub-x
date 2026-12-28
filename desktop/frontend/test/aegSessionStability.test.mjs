import assert from "node:assert/strict";
import test from "node:test";
import { mediaLibrary } from "../src/bridge/library.ts";
import { documents } from "../src/bridge/documents.ts";
import { configureAegSession, beginDocumentLoad, getLoadedDocument } from "../src/aeg-editor/session.ts";
import { docStore } from "../src/aeg-editor/store/docStore.ts";
import { videoStore } from "../src/aeg-editor/store/videoStore.ts";
import { runAegBootSequence } from "../src/aeg-editor/lib/boot.ts";
import { getAegVideoFrameTimes, setAegVideoFrameTimes } from "../src/aeg-editor/lib/media.ts";
import { setupVideo, transcodeToH264 } from "../src/aeg-editor/lib/videoSource.ts";

function openDraft(documentID, mediaID = documentID) {
  configureAegSession({ media: { id: mediaID }, documentID, theme: "light",
    onClose() {}, onSaved() {}, toggleTheme() {} });
  beginDocumentLoad();
}

test("opening a second draft clears the previous document and frame index while its read is pending", async t => {
  const library = { previewURL: mediaLibrary.previewURL, get: mediaLibrary.get };
  const documentBridge = { readSaved: documents.readSaved, peaks: documents.peaks };
  const events = globalThis.document.dispatchEvent;
  t.after(() => {
    Object.assign(mediaLibrary, library);
    Object.assign(documents, documentBridge);
    if (events) globalThis.document.dispatchEvent = events;
    else delete globalThis.document.dispatchEvent;
  });
  globalThis.document.dispatchEvent = () => true;
  const saved = title => ({
    kind: "saved", document: { schema: 1, video_id: "media", document_id: title, title, rev: 1,
      subtitles: [{ id: title, ja: "", zh: title, t0: 1, t1: 2 }], tracks: [] },
  });
  documents.readSaved = async id => saved(id);
  documents.peaks = async () => null;
  mediaLibrary.previewURL = async id => ({ url: id, heavy: false, proxy: false });
  mediaLibrary.get = async () => ({ audioOnly: true });
  const errors = [];
  openDraft("previous", "media");
  await runAegBootSequence(error => errors.push(error));
  assert.equal(docStore.get().assDocument.events[0].text, "previous");
  setAegVideoFrameTimes([0, 1, 2]);
  const stale = Promise.withResolvers();
  const second = Promise.withResolvers();
  documents.readSaved = id => id === "first" ? stale.promise : second.promise;
  openDraft("first", "media");
  const loadFirst = runAegBootSequence(error => errors.push(error));
  assert.equal(docStore.get().assDocument, null);
  assert.equal(getAegVideoFrameTimes(), null);
  openDraft("second", "media");
  const loadSecond = runAegBootSequence(error => errors.push(error));
  second.resolve(saved("second"));
  await loadSecond;
  stale.resolve(saved("first"));
  await loadFirst;
  assert.deepEqual(errors, []);
  assert.equal(getLoadedDocument().document_id, "second");
  assert.equal(docStore.get().assDocument.events[0].text, "second");
});

test("transcode completion applies only to the initiating Aeg draft load", async t => {
  const transcode = mediaLibrary.transcodeToH264;
  t.after(() => { mediaLibrary.transcodeToH264 = transcode; });
  for (const fails of [false, true]) {
    const late = Promise.withResolvers();
    const current = Promise.withResolvers();
    openDraft("first", "media");
    mediaLibrary.transcodeToH264 = id => {
      assert.equal(id, "media");
      return late.promise;
    };
    const first = transcodeToH264();
    // A backup can reload the same media and document ID with a new working copy.
    beginDocumentLoad();
    videoStore.set({ src: "backup-preview" });
    mediaLibrary.transcodeToH264 = () => current.promise;
    const second = transcodeToH264();
    if (fails) late.reject(new Error("old transcode failed"));
    else late.resolve({ url: "stale-preview" });
    await first;
    assert.equal(videoStore.get().src, "backup-preview");
    assert.equal(videoStore.get().transcoding, true);
    current.resolve({ url: "backup-transcoded" });
    await second;
    assert.equal(videoStore.get().src, "backup-transcoded");
    assert.equal(videoStore.get().transcoding, false);
  }
});

test("late proxy build failure from the previous media keeps the current preview badge", async t => {
  const originals = { previewURL: mediaLibrary.previewURL, get: mediaLibrary.get, buildProxy: mediaLibrary.buildProxy };
  t.after(() => Object.assign(mediaLibrary, originals));
  const late = Promise.withResolvers();
  mediaLibrary.previewURL = async id => ({ url: id, heavy: true, proxy: false });
  mediaLibrary.get = async () => ({ audioOnly: false });
  mediaLibrary.buildProxy = id => id === "first" ? late.promise : Promise.resolve();
  openDraft("first");
  await setupVideo();
  openDraft("second");
  await setupVideo();
  late.reject(new Error("stale proxy failure"));
  await late.promise.catch(() => {});
  assert.equal(videoStore.get().src, "second");
  assert.equal(videoStore.get().badge, "准备预览代理…");
});
