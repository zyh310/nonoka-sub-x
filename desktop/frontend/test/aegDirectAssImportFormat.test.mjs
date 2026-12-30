import assert from "node:assert/strict";
import test from "node:test";
import {
  buildAegSharedDocument, commonStylesForAegDocument, prepareAegDirectAssImport, saveAegDocumentExtension,
  serializeAegSharedSegment,
} from "../src/aeg-editor/aegDocumentFormat.ts";
import { createAssAxisSource, taskAxisForRequest } from "../src/subtitles/assAxis.ts";
import { findAegDefinedStyleName } from "../src/aeg-editor/aegEventFields.ts";
import { packSeg } from "../src/editor/store/saveStore.ts";
import { exportAssDocument, importAssDocument, setAssEventOrder, sharedSegmentIDForAssEvent } from "../src/subtitles/sharedDocument.ts";
import { fileURLToPath } from "node:url";
import { createFrontendSsrServer } from "./helpers/viteSsr.mjs";

const sourceText = [
  "[Script Info]", "ScriptType: v4.00+", "PlayResX: 1280", "PlayResY: 720", "",
  "[V4+ Styles]", "Format: Name, Fontname, Fontsize", "Style: JP,Arial,40", "Style: CN,Arial,40", "",
  "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
  "Comment: 0,0:00:00.50,0:00:01.00,JP,Template,0,0,0,,{template source}",
  "Dialogue: 0,0:00:01.00,0:00:02.00,JP,Speaker,0,0,0,,原文の{\\b1}強調{\\b0}",
  "Dialogue: 0,0:00:01.00,0:00:02.00,CN,Speaker,0,0,0,,中文字幕",
  "Dialogue: 0,0:00:02.00,0:00:03.00,CN,Speaker,0,0,0,fx,{generated row}",
  "",
].join("\n");

function editDocument(prepared) {
  return {
    schema: 1, video_id: "loc_aeg_import", document_id: "loc_aeg_import", rev: 0,
    title: "Aeg direct import", source: "fixture.ass", fp: null,
    subtitles: prepared.rows,
    tracks: [],
    track_meta: {
      name: "默认轨", ja: { hidden: false, style: "JP" }, zh: { hidden: false, style: "CN" },
    },
    styles: prepared.styles,
    aeg_document: prepared.aegDocument,
    projection: { schema: 1, mode: "final" },
  };
}

test("Aeg rebuilds old row references before saving and reopening shared rows", () => {
  for (const sourceAss of [undefined, "[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n"]) {
    const edit = editDocument({
      rows: [{ id: "shared-caption", t0: 1, t1: 2, ja: "", zh: "保留译文", ass_event_ids: { ja: "event-0", zh: "event-1" } }],
      styles: "",
    });
    if (sourceAss !== undefined)
      edit.ass_import = { file: "source.ass", encoding: "utf-8", bom: false, passthrough: [] };
    const { document } = buildAegSharedDocument(edit, sourceAss);
    const saved = {
      ...edit,
      subtitles: edit.subtitles.map(serializeAegSharedSegment),
      aeg_document: saveAegDocumentExtension(document, edit),
    };
    const reopened = buildAegSharedDocument(JSON.parse(JSON.stringify(saved)), sourceAss).document;
    assert.deepEqual(reopened.events.map(event => event.text), ["保留译文"]);
    assert.deepEqual(saved.aeg_document.events.map(event => [event.segment_id, event.side]), [["shared-caption", "zh"]]);
  }
});

test("workbench complete import keeps the identified bilingual pair with karaoke and template Events", async t => {
  const server = await createFrontendSsrServer(t, { root: fileURLToPath(new URL("..", import.meta.url)) });
  const { readAxisSource } = await server.ssrLoadModule("/src/components/AssImportDialog.tsx");
  const { importWorkbenchAxis } = await server.ssrLoadModule("/src/app/importWorkbenchAxis.ts");
  const { documents } = await server.ssrLoadModule("/src/bridge/documents.ts");
  const ass = sourceText.replace("{\\b1}強調{\\b0}", "{\\k20}強調") + [
    "Dialogue: 0,0:00:03.00,0:00:04.00,CN,,0,0,0,,请打开门",
    "Dialogue: 0,0:00:04.00,0:00:05.00,CN,,0,0,0,,早上好",
    "Dialogue: 0,0:00:05.00,0:00:06.00,CN,,0,0,0,,今天下雨了",
    "Dialogue: 0,0:00:06.005,0:00:07.00,CN,,0,0,0,,保留非标准时间行",
  ].join("\n");
  const file = new File([ass], "sample.ass");
  const source = await readAxisSource(file, "aeg");
  assert.equal(source.aeg.completeOnly, true);
  assert.equal(source.aeg.axis.nativeParse.kind, "zh", "the whole-file ratio misses this clear pair");
  const native = await readAxisSource(file, "nnk");
  assert.ok(native.parse.parts.flat().includes("保留非标准时间行"));
  let initial;
  t.mock.method(documents, "importAxis", async input => {
    initial = structuredClone(input);
    return editDocument({ rows: input.axis.rows, styles: input.styles, aegDocument: input.aegDocument });
  });
  const { document } = await importWorkbenchAxis({ id: "loc_aeg_import", title: "sample", sourcePath: "test.mp4" }, source, "aeg");
  assert.equal(initial.axis.kind, "bi");
  assert.equal(initial.axis.import_role, undefined);
  assert.equal(document.subtitles.length, 4);
  assert.equal(document.subtitles[0].ja, "原文の{\\k20}強調");
  assert.equal(document.subtitles[0].zh, "中文字幕");
  const aeg = buildAegSharedDocument(document).document;
  assert.equal(aeg.events.length, 8);
  assert.equal(aeg.events[0].kind, "Comment");
  assert.equal(aeg.events[3].fields.effect, "fx");
  assert.equal(aeg.events[7].fields.start, "0:00:06.005");
  assert.equal(document.aeg_document.events[7].segment_id, undefined);
});

test("opening an NNK row with punctuation in its Style keeps the shared body intact", () => {
  const style = "Line,Break\nStyle";
  const edit = { ...editDocument({ rows: [{ id: "row", t0: 1, t1: 2, ja: "", zh: "字幕", style: { zh: style } }],
    styles: "", aegDocument: undefined }) };
  const { document } = buildAegSharedDocument(edit);
  assert.deepEqual(document.events.map(event => [event.fields.style, event.text]), [[style, "字幕"]]);
  edit.aeg_document = saveAegDocumentExtension(document, edit);
  assert.equal(edit.subtitles[0].style.zh, style);
});

test("changing an existing ASS style to another undefined name or an empty name preserves the field", () => {
  const source = importAssDocument(sourceText.replace(",CN,Speaker", ",Missing,Speaker"));
  const edit = editDocument(prepareAegDirectAssImport(source, createAssAxisSource(source).forKind("bi").rows));
  const { document } = buildAegSharedDocument(edit);
  const translation = document.events.find(event => event.text === "中文字幕");
  for (const name of ["StillMissing", ""]) {
    translation.fields.style = name;
    edit.aeg_document = saveAegDocumentExtension(document, edit);
    assert.equal(edit.subtitles[0].style.zh, name);
    const { document: reopened } = buildAegSharedDocument(structuredClone(edit));
    assert.equal(reopened.events.find(event => event.id === translation.id).fields.style, name);
  }
});

test("default-Aeg direct import writes one shared ASS body and reopens edited rows", () => {
  const source = importAssDocument(sourceText);
  const parsed = createAssAxisSource(source).forKind("bi");
  const taskRows = createAssAxisSource(source).forKind("ja").rows;
  const prepared = prepareAegDirectAssImport(source, parsed.rows);
  const preparedTask = prepareAegDirectAssImport(source, taskRows);
  const anotherSource = importAssDocument(sourceText.replace("原文の", "別作品の"));
  const preparedAnotherSource = prepareAegDirectAssImport(anotherSource, createAssAxisSource(anotherSource).forKind("bi").rows);
  const shared = prepared.rows[0];

  assert.equal(prepared.rows.length, 1);
  assert.equal(shared.ja, "原文の{\\b1}強調{\\b0}");
  assert.equal(shared.zh, "中文字幕");
  assert.equal(shared.id, sharedSegmentIDForAssEvent("event-1", source.sourceIdentity),
    "the Aeg shared row is namespaced by source document identity");
  assert.notEqual(shared.id, taskRows.find(row => row.source_ass_event_id === "event-1")?.id,
    "Aeg direct import scopes shared rows while the ordinary NNK task identity stays unchanged");
  assert.equal(preparedTask.rows.find(row => row.source_ass_event_id === "event-1")?.id, shared.id,
    "the Aeg task import uses the same scoped row as its saved shared document");
  assert.equal(preparedTask.aegDocument.events.find(event => event.id === "event-1")?.segment_id, shared.id,
    "the task-seeded Aeg extension retains its source Event association");
  assert.notEqual(shared.id, preparedAnotherSource.rows[0].id,
    "two ASS documents with the same local Event IDs cannot collide in the Aeg document");
  assert.deepEqual(shared.style, { ja: "JP", zh: "CN" });
  assert.ok(shared.id);
  assert.equal(Object.hasOwn(shared, "ass_event_ids"), false,
    "the initial common row does not duplicate its Aeg extension association");
  assert.equal(prepared.styles.includes("Style: JP,Arial,40"), true);
  assert.equal(Object.hasOwn(prepared, "assDocument"), false);
  assert.equal(Object.hasOwn(prepared.aegDocument, "style_ids"), false);
  assert.deepEqual(prepared.aegDocument.nodes.filter(node => node.kind === "style"), [
    { kind: "style", name: "JP" }, { kind: "style", name: "CN" },
  ]);

  const mapped = new Map(prepared.aegDocument.events.filter(event => event.segment_id)
    .map(event => [event.id, event]));
  assert.equal(mapped.size, 2);
  for (const event of mapped.values()) {
    assert.equal(event.segment_id, shared.id);
    assert.equal(Object.hasOwn(event, "text"), false);
    assert.equal(Object.hasOwn(event.fields, "text"), false);
    assert.equal(Object.hasOwn(event.fields, "start"), false);
    assert.equal(Object.hasOwn(event.fields, "end"), false);
    assert.equal(Object.hasOwn(event.fields, "style"), false);
  }
  const template = prepared.aegDocument.events.find(event => event.kind === "Comment");
  const generated = prepared.aegDocument.events.find(event => event.fields.effect === "fx");
  assert.equal(template.text, "{template source}");
  assert.equal(Object.hasOwn(template, "segment_id"), false);
  assert.equal(generated.text, "{generated row}");
  assert.equal(Object.hasOwn(generated, "segment_id"), false);
  assert.deepEqual(prepared.aegDocument.events.map(event => event.id), ["event-0", "event-1", "event-2", "event-3"]);
  assert.equal(Object.hasOwn(prepared.aegDocument, "event_order"), false);

  const edit = editDocument(prepared);
  const boot = buildAegSharedDocument(edit);
  const JapaneseEvent = boot.document.events.find(event => event.id === "event-1");
  assert.equal(JapaneseEvent.text, "原文の{\\b1}強調{\\b0}");
  JapaneseEvent.text = "修订{\\b1}正文{\\b0}";
  JapaneseEvent.fields.start = "0:00:01.25";
  JapaneseEvent.fields.end = "0:00:02.25";
  const ChineseEvent = boot.document.events.find(event => event.id === "event-2");
  ChineseEvent.fields.start = "0:00:01.25";
  ChineseEvent.fields.end = "0:00:02.25";
  const storedExtension = saveAegDocumentExtension(boot.document, edit);
  const persisted = {
    ...edit,
    subtitles: edit.subtitles.map(serializeAegSharedSegment),
    aeg_document: storedExtension,
  };
  assert.equal(Object.hasOwn(persisted, "ass_document"), false);
  assert.equal(persisted.subtitles[0].ja, "修订{\\b1}正文{\\b0}");
  assert.equal(persisted.subtitles[0].t0, 1.25);
  assert.equal(persisted.subtitles[0].t1, 2.25);
  const reopened = buildAegSharedDocument(structuredClone(persisted));
  const reopenedJapanese = reopened.document.events.find(event => event.id === "event-1");
  assert.equal(reopenedJapanese.text, "修订{\\b1}正文{\\b0}");
  assert.equal(reopenedJapanese.fields.start, "0:00:01.25");
  assert.equal(reopenedJapanese.fields.end, "0:00:02.25");
  assert.equal(reopened.document.events.find(event => event.id === "event-0").text, "{template source}");
});

test("Aeg reopens and exports an undefined referenced Style name without replacing it", () => {
  const source = importAssDocument(sourceText.replace(
    "Dialogue: 0,0:00:01.00,0:00:02.00,JP,Speaker",
    "Dialogue: 0,0:00:01.00,0:00:02.00,MissingStyle,Speaker",
  ));
  const parsed = createAssAxisSource(source).forKind("bi");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);
  const edit = editDocument(prepared);

  assert.deepEqual(prepared.rows[0].style, { ja: "MissingStyle", zh: "CN" });
  const boot = buildAegSharedDocument(edit);
  assert.equal(boot.document.events.find(event => event.id === "event-1")?.fields.style, "MissingStyle");

  const extension = saveAegDocumentExtension(boot.document, edit);
  const reopened = buildAegSharedDocument({ ...edit, aeg_document: extension });
  assert.equal(reopened.document.events.find(event => event.id === "event-1")?.fields.style, "MissingStyle");
  assert.match(exportAssDocument(reopened.document), /Dialogue: .*?,MissingStyle,/);
});

test("Aeg preserves an explicitly empty Event Style through save, reopen, and ASS export", () => {
  const source = importAssDocument(sourceText.replace(
    "Dialogue: 0,0:00:01.00,0:00:02.00,JP,Speaker",
    "Dialogue: 0,0:00:01.00,0:00:02.00,,Speaker",
  ));
  const parsed = createAssAxisSource(source).forKind("bi");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);
  const edit = editDocument(prepared);

  assert.deepEqual(prepared.rows[0].style, { ja: "", zh: "CN" });
  const boot = buildAegSharedDocument(edit);
  assert.equal(boot.document.events.find(event => event.id === "event-1")?.fields.style, "");
  const extension = saveAegDocumentExtension(boot.document, edit);
  const reopened = buildAegSharedDocument({ ...edit, aeg_document: extension });
  assert.equal(reopened.document.events.find(event => event.id === "event-1")?.fields.style, "");
  assert.match(exportAssDocument(reopened.document), /Dialogue: .*?,,Speaker,/);
});

test("NNK save payload keeps an empty Aeg Event Style for the next editor", () => {
  const source = importAssDocument([
    "[V4+ Styles]", "Format: Name, Fontname, Fontsize", "Style: CN,Arial,40", "",
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    "Dialogue: 0,0:00:01.00,0:00:02.00,,Speaker,0,0,0,,未指定样式", "",
  ].join("\n"));
  const parsed = createAssAxisSource(source).forKind("zh");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);
  const edit = editDocument(prepared);
  const opened = buildAegSharedDocument(edit).document;
  const savedExtension = saveAegDocumentExtension(opened, edit);
  const packed = packSeg(edit.subtitles[0], 0);

  assert.deepEqual(packed.style, { zh: "" }, "NNK's generic row serializer keeps the explicit common-field value");
  const reopened = buildAegSharedDocument({
    ...edit,
    subtitles: [packed],
    aeg_document: savedExtension,
  }).document;
  const event = reopened.events.find(candidate => candidate.id === opened.events[0].id);
  assert.equal(event?.fields.style, "", "Aeg reopens the same blank Event Style after NNK save");
});

test("Aeg preserves a valid case-insensitive Style alias in the Event and resolves it for the control", () => {
  const source = importAssDocument(sourceText.replace("Style: CN,Arial,40", "Style: cn,Arial,40"));
  const parsed = createAssAxisSource(source).forKind("bi");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);
  const edit = editDocument(prepared);

  assert.deepEqual(prepared.rows[0].style, { ja: "JP", zh: "CN" });
  const boot = buildAegSharedDocument(edit);
  const translation = boot.document.events.find(event => event.id === "event-2");
  assert.equal(translation?.fields.style, "CN");
  assert.equal(findAegDefinedStyleName(boot.document.styles.map(style => style.fields.name), translation?.fields.style ?? ""), "cn");

  const extension = saveAegDocumentExtension(boot.document, edit);
  const reopened = buildAegSharedDocument({ ...edit, aeg_document: extension });
  assert.equal(reopened.document.events.find(event => event.id === "event-2")?.fields.style, "CN");
  assert.match(exportAssDocument(reopened.document), /Dialogue: .*?,CN,/);
});

test("Aeg table order is saved in the Event array while source node slots stay unchanged", () => {
  const source = importAssDocument(sourceText);
  const parsed = createAssAxisSource(source).forKind("bi");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);
  const edit = editDocument(prepared);
  const { document } = buildAegSharedDocument(edit);
  const originalNodes = structuredClone(document.nodes);
  const tableOrder = [...document.eventOrder].reverse();

  setAssEventOrder(document, tableOrder);
  const aegDocument = saveAegDocumentExtension(document, edit);

  assert.equal(Object.hasOwn(aegDocument, "event_order"), false,
    "the saved extension has only one persistent Event order");
  assert.deepEqual(aegDocument.events.map(event => event.id), tableOrder,
    "the Event array follows the user's subtitle-table order");
  assert.deepEqual(aegDocument.nodes.map(node => node.kind === "style"
    ? { kind: "style", name: node.name }
    : node), originalNodes.map(node => node.kind === "style"
      ? { kind: "style", name: document.styles.find(style => style.id === node.styleId)?.fields.name }
      : node),
  "ASS nodes keep their original script positions while style IDs are replaced by names");
  assert.equal(aegDocument.events.find(event => event.kind === "Comment").text, "{template source}");
  assert.equal(aegDocument.events.find(event => event.fields.effect === "fx").text, "{generated row}");

  const reopened = buildAegSharedDocument({ ...edit, aeg_document: aegDocument });
  assert.deepEqual(reopened.document.eventOrder, tableOrder,
    "reopen derives the runtime table order from the stored Event array");
  assert.deepEqual(reopened.document.nodes, originalNodes);
  assert.equal(reopened.document.events.find(event => event.kind === "Comment").text, "{template source}");
  assert.equal(reopened.document.events.find(event => event.fields.effect === "fx").text, "{generated row}");
});

test("Aeg style nodes use exact names and duplicate-name occurrence instead of a style ID table", () => {
  const duplicateNameSource = sourceText
    .replace("Style: JP,Arial,40", "Style: Twin,Arial,40")
    .replace("Style: CN,Arial,40", "Style: Twin,Arial,50")
    .replace(",JP,Speaker", ",Twin,Speaker")
    .replace(",CN,Speaker", ",Twin,Speaker");
  const uniqueNameSource = sourceText.replace("Style: CN,Arial,40", "Style: CN,Arial,50");

  for (const [sourceTextForCase, expectedNames, expectedFontSizes] of [
    [uniqueNameSource, ["JP", "CN"], ["40", "50"]],
    [duplicateNameSource, ["Twin", "Twin"], ["40", "50"]],
  ]) {
    const source = importAssDocument(sourceTextForCase);
    const parsed = createAssAxisSource(source).forKind("bi");
    const prepared = prepareAegDirectAssImport(source, parsed.rows);
    const edit = editDocument(prepared);
    const { document } = buildAegSharedDocument(edit);
    document.styles.reverse();

    const aegDocument = saveAegDocumentExtension(document, edit);
    const storedStyleNodes = aegDocument.nodes.filter(node => node.kind === "style");
    assert.equal(Object.hasOwn(aegDocument, "style_ids"), false);
    assert.deepEqual(storedStyleNodes.map(node => node.name), expectedNames);
    if (expectedNames[0] === "Twin")
      assert.deepEqual(storedStyleNodes.map(node => node.occurrence), [1, 0],
        "duplicate names point to their root styles definitions, independent of node order");
    else
      assert.ok(storedStyleNodes.every(node => !Object.hasOwn(node, "occurrence")));

    const reopened = buildAegSharedDocument({
      ...edit,
      styles: commonStylesForAegDocument(document),
      aeg_document: aegDocument,
    }).document;
    const resolvedStyles = reopened.nodes.filter(node => node.kind === "style").map(node =>
      reopened.styles.find(style => style.id === node.styleId));
    assert.deepEqual(resolvedStyles.map(style => style?.fields.name), expectedNames);
    assert.deepEqual(resolvedStyles.map(style => style?.fields.fontsize), expectedFontSizes);
  }
});

test("Aeg-only ASS direct import maps valid dialogue without a native axis and keeps comments independent", () => {
  const source = importAssDocument(sourceText);
  const prepared = prepareAegDirectAssImport(source, [], true);
  assert.equal(prepared.rows.length, 2);
  assert.deepEqual(prepared.rows.map(row => row.zh), ["原文の{\\b1}強調{\\b0}", "中文字幕"]);
  assert.deepEqual(prepared.rows.map(row => row.t0), [1, 1]);
  assert.ok(prepared.rows.every(row => row.id && !Object.hasOwn(row, "ass_event_ids")));
  const mapped = prepared.aegDocument.events.filter(event => event.segment_id && event.side);
  assert.equal(mapped.length, 2);
  assert.ok(mapped.every(event => prepared.rows.some(row => row.id === event.segment_id)));
  const comments = prepared.aegDocument.events.filter(event => event.kind === "Comment");
  assert.equal(comments.length, 1);
  assert.equal(comments[0].text, "{template source}");
  assert.equal(prepared.aegDocument.events.find(event => event.fields.effect === "fx").text, "{generated row}");
  assert.equal(mapped.length, prepared.rows.length);
});

test("Aeg direct import keeps varying paired-side styles on shared rows", () => {
  const source = importAssDocument([
    "[Script Info]", "ScriptType: v4.00+", "",
    "[V4+ Styles]", "Format: Name, Fontname, Fontsize",
    "Style: JP,Arial,40", "Style: CN,Arial,40", "Style: CN-Top,Arial,30", "",
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    "Dialogue: 0,0:00:01.00,0:00:02.00,JP,,0,0,0,,こんにちは",
    "Dialogue: 0,0:00:01.00,0:00:02.00,CN,,0,0,0,,你好",
    "Dialogue: 0,0:00:03.00,0:00:04.00,JP,,0,0,0,,おはよう",
    "Dialogue: 0,0:00:03.00,0:00:04.00,CN-Top,,0,0,0,,早上好",
    "",
  ].join("\n"));
  const parsed = createAssAxisSource(source).forKind("bi");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);

  assert.equal(prepared.rows.length, 2, "both reliable original/translation pairs stay shared rows");
  assert.deepEqual(prepared.rows.map(row => [row.ja, row.zh, row.t0, row.t1]), [
    ["こんにちは", "你好", 1, 2],
    ["おはよう", "早上好", 3, 4],
  ]);
  assert.deepEqual(prepared.rows.map(row => row.style), [
    { ja: "JP", zh: "CN" },
    { ja: "JP", zh: "CN-Top" },
  ]);
  assert.deepEqual(new Set(prepared.rows.map(row => row.spk)), new Set([""]),
    "a translation Style change does not create a new track per style combination");

  const edit = editDocument(prepared);
  const boot = buildAegSharedDocument(edit);
  const topTranslation = boot.document.events.find(event => event.id === "event-3");
  topTranslation.fields.style = "CN";
  const savedExtension = saveAegDocumentExtension(boot.document, edit);
  const persisted = {
    ...edit,
    subtitles: edit.subtitles.map(serializeAegSharedSegment),
    aeg_document: savedExtension,
  };
  assert.deepEqual(persisted.subtitles.map(row => row.style), [
    { ja: "JP", zh: "CN" },
    { ja: "JP" },
  ]);
  const reopened = buildAegSharedDocument(structuredClone(persisted));
  assert.equal(reopened.document.events.find(event => event.id === "event-0").fields.style, "JP");
  assert.equal(reopened.document.events.find(event => event.id === "event-1").fields.style, "CN");
  assert.equal(reopened.document.events.find(event => event.id === "event-2").fields.style, "JP");
  assert.equal(reopened.document.events.find(event => event.id === "event-3").fields.style, "CN");
});

test("Aeg direct import groups independent rows by Style and separates same-side overlap", () => {
  const source = importAssDocument([
    "[Script Info]", "ScriptType: v4.00+", "",
    "[V4+ Styles]", "Format: Name, Fontname, Fontsize", "Style: CN,Arial,40", "Style: Sign,Arial,40", "",
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    "Dialogue: 0,0:00:01.00,0:00:02.00,CN,,0,0,0,,第一行",
    "Dialogue: 0,0:00:01.50,0:00:02.50,CN,,0,0,0,,重叠行",
    "Dialogue: 0,0:00:03.00,0:00:04.00,CN,,0,0,0,,后续行",
    "Dialogue: 0,0:00:05.00,0:00:06.00,Sign,,0,0,0,,提示行",
    "",
  ].join("\n"));
  const parsed = createAssAxisSource(source).forKind("zh");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);

  assert.deepEqual(prepared.rows.map(row => row.spk), ["CN", "CN (2)", "CN", "Sign"]);
  assert.deepEqual(prepared.rows.map(row => row.style), [
    { zh: "CN" }, { zh: "CN" }, { zh: "CN" }, { zh: "Sign" },
  ]);
});

test("Aeg direct import uses Event-side identity to group empty Dialogue rows", () => {
  const source = importAssDocument([
    "[Script Info]", "ScriptType: v4.00+", "",
    "[V4+ Styles]", "Format: Name, Fontname, Fontsize", "Style: CN,Arial,40", "",
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    "Dialogue: 0,0:00:01.00,0:00:02.00,CN,,0,0,0,,",
    "Dialogue: 0,0:00:01.50,0:00:02.50,CN,,0,0,0,,",
    "",
  ].join("\n"));
  const parsed = createAssAxisSource(source).forKind("zh");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);

  assert.deepEqual(prepared.rows.map(row => [row.zh, row.spk, row.style]), [
    ["", "CN", { zh: "CN" }],
    ["", "CN (2)", { zh: "CN" }],
  ]);
  assert.ok(prepared.rows.every(row => !Object.hasOwn(row, "ass_event_ids")));
});

test("Japanese Aeg direct import groups same-time rows by their source Event Styles", () => {
  const source = importAssDocument([
    "[Script Info]", "ScriptType: v4.00+", "",
    "[V4+ Styles]", "Format: Name, Fontname, Fontsize",
    "Style: Caption A,Arial,40", "Style: Caption B,Arial,40", "",
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    "Dialogue: 0,0:00:01.00,0:00:02.00,Caption A,,0,0,0,,同時刻の原文 A",
    "Dialogue: 0,0:00:01.00,0:00:02.00,Caption B,,0,0,0,,同時刻の原文 B",
    "",
  ].join("\n"));
  const parsed = createAssAxisSource(source).forKind("ja");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);

  assert.deepEqual(prepared.rows.map(row => [row.ja, row.style, row.spk]), [
    ["同時刻の原文 A", { ja: "Caption A" }, "Caption A"],
    ["同時刻の原文 B", { ja: "Caption B" }, "Caption B"],
  ]);
});

test("Japanese Aeg tasks send cleaned source text while their local document retains ASS text", () => {
  const rawText = String.raw`{\an8}日本語\Nかな`;
  const source = importAssDocument([
    "[Script Info]", "ScriptType: v4.00+", "",
    "[V4+ Styles]", "Format: Name, Fontname, Fontsize", "Style: Main,Arial,40", "",
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    `Dialogue: 0,0:00:01.00,0:00:02.00,Main,,0,0,0,,${rawText}`, "",
  ].join("\n"));
  const parsed = createAssAxisSource(source, { preserveSourceIdentity: true }).forKind("ja");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);
  const requestAxis = taskAxisForRequest(
    { kind: parsed.kind, filename: "source.ass", rows: parsed.rows },
    { nativeAssEventOrder: true },
  );

  assert.equal(prepared.rows[0].ja, rawText, "the local shared document keeps the original ASS body");
  assert.equal(requestAxis.rows[0].ja, "日本語\nかな", "NNK receives the already-cleaned Japanese axis text");
  assert.equal(Object.hasOwn(requestAxis.rows[0], "source_ass_event_id"), false);
});

test("Aeg direct import assigns a separate lane hint to each of eleven same-Style overlaps", () => {
  const dialogueRows = Array.from({ length: 11 }, (_, index) =>
    `Dialogue: 0,0:00:01.00,0:00:02.00,CN,,0,0,0,,同时行${index + 1}`);
  const source = importAssDocument([
    "[Script Info]", "ScriptType: v4.00+", "",
    "[V4+ Styles]", "Format: Name, Fontname, Fontsize", "Style: CN,Arial,40", "",
    "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    ...dialogueRows, "",
  ].join("\n"));
  const parsed = createAssAxisSource(source).forKind("zh");
  const prepared = prepareAegDirectAssImport(source, parsed.rows);

  assert.equal(prepared.rows.length, 11);
  assert.equal(new Set(prepared.rows.map(row => row.spk)).size, 11);
  assert.equal(prepared.rows[0].spk, "CN");
  assert.equal(prepared.rows.some(row => row.spk === "CN (11)"), true);
});
