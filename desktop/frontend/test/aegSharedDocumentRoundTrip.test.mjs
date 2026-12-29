import assert from "node:assert/strict";
import test from "node:test";

import { docStore } from "../src/editor/store/docStore.ts";
import { configureEditorSession, setLoadedDocument, backHome as closeNnk } from "../src/editor/session.ts";
import { markDirty as markNnkDirty, doSave as saveNnk, manualSave as manualSaveNnk } from "../src/editor/store/saveStore.ts";
import { reloadDocument } from "../src/editor/lib/boot.ts";
import { buildAss as buildNnkAss, buildPreviewAss } from "../src/editor/lib/assBuild.ts";
import { getPlayRes, getStyleMap } from "../src/editor/ass.ts";
import { mapSegs, mapDocumentTracks } from "../src/editor/lib/screenTextDoc.ts";
import { buildAegSharedDocument, commonStylesForAegDocument, prepareAegDirectAssImport } from "../src/aeg-editor/aegDocumentFormat.ts";
import { documentState } from "../src/aeg-editor/lib/boot.ts";
import { buildAss as buildAegAss, buildRenderAss } from "../src/aeg-editor/lib/assBuild.ts";
import { renderSharedAssWithEffects } from "../src/aeg-editor/lib/sharedEffectRender.ts";
import { docStore as aegDocStore } from "../src/aeg-editor/store/docStore.ts";
import { markDirty as markAegDirty, manualSave as manualSaveAeg, resetSaveSession } from "../src/aeg-editor/store/saveStore.ts";
import { configureAegSession, beginDocumentLoad, setLoadedDocument as setLoadedAeg, backHome as closeAeg } from "../src/aeg-editor/session.ts";
import { documents } from "../src/bridge/documents.ts";
import { defaultEffectParams } from "../src/subtitles/effects.ts";
import { parseAssFile } from "../src/subtitles/ass/file.ts";
import { editableAegRows, packAegRows } from "../src/subtitles/aegNnk.ts";
import { exportAssDocument, importAssDocument } from "../src/subtitles/sharedDocument.ts";
import { patchStyleText } from "../src/subtitles/styleEdit.ts";
import { parseSheet } from "../src/subtitles/styles.ts";

test("NNK saves edited text without dropping Aeg events or their row links", async () => {
  const source = importAssDocument([
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    String.raw`Dialogue: 0,0:00:01.00,0:00:02.00,JP,,0,0,0,,{\b1}こんにちは`,
    "Dialogue: 0,0:00:01.00,0:00:02.00,CN,,0,0,0,,你好",
    "Comment: 0,0:00:00.00,0:00:00.00,CN,,0,0,0,template line,模板",
    "",
  ].join("\n"));
  const [ja, zh] = source.events;
  const prepared = prepareAegDirectAssImport(source, [{
    t0: 1, t1: 2, ja: ja.text, zh: zh.text, spk: "",
    ass_event_ids: { ja: ja.id, zh: zh.id },
  }]);
  const id = "loc_shared_aeg";
  const initial = {
    schema: 1, video_id: id, title: "Shared subtitles", rev: 1,
    subtitles: prepared.rows, tracks: [], track_meta: docStore.get().trackMeta,
    styles: prepared.styles, aeg_document: JSON.parse(JSON.stringify(prepared.aegDocument)),
  };
  configureEditorSession({ media: { id }, onSaved() {} });
  setLoadedDocument(initial);
  docStore.set({
    rev: initial.rev, title: initial.title, styles: initial.styles, effects: [],
    segs: mapSegs(initial.subtitles), tracks: mapDocumentTracks(initial.tracks), trackMeta: initial.track_meta,
  });

  let saved;
  docStore.get().segs[0].zh = "NNK 改译文";
  markNnkDirty();
  await saveNnk({
    read: async () => initial,
    save: async (videoID, payload) => {
      assert.equal(videoID, id);
      saved = { ...JSON.parse(JSON.stringify(payload)), rev: initial.rev + 1 };
      return saved;
    },
  });

  assert.deepEqual(saved.aeg_document, initial.aeg_document);
  assert.equal(saved.subtitles[0].id, initial.subtitles[0].id);
  const reopened = buildAegSharedDocument(saved).document;
  assert.deepEqual(reopened.events.map(event => event.id), [ja.id, zh.id, source.events[2].id]);
  assert.deepEqual(reopened.events.map(event => event.text), [ja.text, "NNK 改译文", "模板"]);
});

const lineSpacing = "; NonokaStyleExt: Main,linespacing=18";
const styleRow = "Style: Main,Arial,22,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,7,10,10,10,1";
const cue = String.raw`{\pos(90,80)}第一行\N第二行`;
const generatedCue = String.raw`{\pos(400,400)\fs100}已生成`;

function styleSample(info) {
  return ["[Script Info]", "ScriptType: v4.00+", ...info, "", "[V4+ Styles]",
    "Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding",
    styleRow, lineSpacing, "; ordinary source comment", "", "[Events]",
    "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    "Dialogue: 0,0:00:01.00,0:00:04.00,Main,,0,0,0,," + cue,
    "Dialogue: 0,0:00:05.00,0:00:06.00,Main,,0,0,0,fx," + generatedCue, "",
  ].join("\n");
}

test("Aeg keeps a line-spacing edit made during the NNK save", () => {
  const source = importAssDocument(styleSample([])
    .replace(lineSpacing, lineSpacing + ",template=Parent\n; NonokaStyleExt: Main,custom=keep"));
  for (const legacy of [false, true]) {
    const prepared = prepareAegDirectAssImport(source, [], true);
    let saved = {
      subtitles: prepared.rows, tracks: [], aeg_document: prepared.aegDocument,
      styles: legacy ? prepared.styles.split("\n").filter(line => !line.startsWith("; NonokaStyleExt:")).join("\n")
        : prepared.styles,
      track_meta: { name: "默认轨", ja: { hidden: false, style: null }, zh: { hidden: false, style: null } },
    };
    for (const spacing of [26, 0]) {
      const draft = editableAegRows(structuredClone(saved));
      draft.styles = patchStyleText(draft.styles, "Main", { linespacing: spacing }).text;
      saved = packAegRows(saved, draft);
      const reopened = buildAegSharedDocument(structuredClone(saved)).document;
      for (const styles of [commonStylesForAegDocument(reopened), exportAssDocument(reopened)]) {
        assert.deepEqual(parseSheet(styles).ext.Main, {
          template: "Parent", custom: "keep", ...(spacing ? { linespacing: String(spacing) } : {}),
        });
      }
    }
  }
});

test("preserving a NNK line-spacing extension does not apply it to Aeg-generated effects", () => {
  const source = importAssDocument(styleSample(["PlayResX: 640", "PlayResY: 360"])
    .replace(String.raw`{\pos(90,80)}`, ""));
  const [event] = source.events;
  const lane = { hidden: false, style: "Main" };
  const output = renderSharedAssWithEffects(source, {
    segs: [{ t0: 1, t1: 4, ja: "", zh: event.text, ass_event_ids: { zh: event.id } }],
    tracks: [],
    trackMeta: { name: "默认轨", ja: lane, zh: lane },
    effects: [{
      id: "fx", templateId: "character-particle", enabled: true, target: { scope: "all" },
      params: { ...defaultEffectParams("character-particle"), particleCount: 0 },
    }],
  });
  assert.deepEqual(output.skipped, []);
  assert.ok(output.ass.includes(lineSpacing));
  assert.deepEqual(importAssDocument(output.ass).events.slice(0, -1)
    .map(line => line.text.match(/\\pos\(\d+,(\d+)\)/)?.[1]), ["21", "21", "21", "43", "43", "43"]);
});

for (const [name, info, expected] of [
  ["without PlayRes", [], { x: 384, y: 288 }],
  ["with PlayResX only", ["PlayResX: 1280"], { x: 1280, y: 1024 }],
  ["with an odd PlayResX only", ["PlayResX: 641"], { x: 641, y: 480 }],
  ["with PlayResY only", ["PlayResY: 362"], { x: 482, y: 362 }],
  ["with explicit PlayRes", ["PlayResX: 640", "PlayResY: 360"], { x: 640, y: 360 }],
  ["with repeated PlayResX", ["PlayResX: 384", "PlayResX: 640", "PlayResY: 360"], { x: 640, y: 360 }],
]) {
  test(`Aeg save, NNK open and save, and Aeg reopen preserve shared style ${name}`, async t => {
    const sourceAss = styleSample(info);
    const source = importAssDocument(sourceAss);
    const prepared = prepareAegDirectAssImport(source, [], true);
    const id = "loc_shared_style";
    let saved = {
      schema: 1, video_id: id, title: "Shared style", rev: 0, effects: [],
      subtitles: prepared.rows, tracks: [], styles: prepared.styles, aeg_document: prepared.aegDocument,
      track_meta: { name: "默认轨", ja: { hidden: false, style: null }, zh: { hidden: false, style: null } },
    };
    const read = () => JSON.parse(JSON.stringify(saved));
    t.mock.method(documents, "read", async () => read());
    t.mock.method(documents, "peaks", async () => null);
    t.mock.method(documents, "save", async (videoID, payload) => {
      assert.equal(videoID, id);
      assert.equal(payload.rev, saved.rev);
      saved = { ...JSON.parse(JSON.stringify(payload)), rev: saved.rev + 1 };
      delete saved.aeg_styles_authoritative;
      return read();
    });
    let closes = 0;
    const session = { media: { id, duration: 6 }, theme: "light", onClose: () => closes++, onSaved() {}, toggleTheme() {} };
    const openAeg = () => {
      configureAegSession(session);
      const snapshot = read();
      assert.equal(setLoadedAeg(snapshot, true, beginDocumentLoad()), true);
      resetSaveSession();
      aegDocStore.set(documentState(snapshot, id));
    };
    openAeg();
    const initialAegPreview = buildRenderAss();
    const initialAegExport = buildAegAss();
    markAegDirty();
    assert.deepEqual(await manualSaveAeg(), { kind: "saved" });
    assert.equal(saved.rev, 1);
    const aegSavedStyles = saved.styles;
    closeAeg();

    configureEditorSession(session);
    await reloadDocument();
    const nnkResolution = getPlayRes();
    const nnkStyle = getStyleMap().Main;
    const nnkPreview = buildPreviewAss();
    const nnkExport = buildNnkAss();
    docStore.get().segs[0].t1 = 4.5;
    markNnkDirty();
    await manualSaveNnk();
    assert.equal(saved.rev, 2);
    closeNnk();
    assert.equal(closes, 2);

    openAeg();
    const reopenedAegPreview = buildRenderAss();
    const reopened = exportAssDocument(aegDocStore.get().assDocument);
    assert.equal(exportAssDocument(source), sourceAss);
    assert.ok(reopened.includes(lineSpacing));
    assert.ok(reopened.includes("; ordinary source comment"));
    assert.equal(parseAssFile(reopened).events[0].fields.end, "0:00:04.50");
    assert.equal(parseAssFile(reopened).events[0].fields.text, cue);
    for (const styles of [commonStylesForAegDocument(source), aegSavedStyles, saved.styles]) {
      assert.deepEqual(parseSheet(styles).playRes, expected, "shared styles explicitly carry the ASS coordinate space");
      assert.ok(styles.includes(lineSpacing), "the shared styles carry the extension comment");
      assert.ok(!styles.includes("; ordinary source comment"), "ordinary ASS comments remain in the source");
    }
    assert.deepEqual(nnkResolution, expected);
    assert.equal(nnkStyle.size, 22);
    assert.equal(nnkStyle.lineSpacing, 18);
    for (const output of [initialAegPreview, initialAegExport, nnkPreview, nnkExport, reopenedAegPreview]) {
      const file = parseAssFile(output);
      assert.deepEqual(file.lines.map(line => line.text).filter(text => /^PlayRes[XY]:/.test(text)), info,
        "rendering and export keep the source headers and do not resample the ASS");
      assert.ok(output.includes(styleRow));
      assert.ok(output.includes(lineSpacing));
      assert.equal(file.events.find(event => event.fields.effect === "fx").fields.text, generatedCue);
      if (output !== nnkPreview) assert.equal(file.events[0].fields.text, cue);
    }
    const preview = parseAssFile(nnkPreview);
    assert.match(preview.events[0].fields.text, /\\pos\(90,80\)/);
    assert.ok(preview.events[0].fields.text.includes(String.raw`\fs18\fscy100\bord0\shad0\alpha&HFF&`),
      "NNK's native preview applies the saved line spacing");
  });
}
