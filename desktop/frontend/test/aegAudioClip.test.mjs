import assert from "node:assert/strict";
import test from "node:test";

import { registerAegAudioClipCommand } from "../src/aeg-editor/aegAudioClip.ts";
import { aegCommandState, executeAegCommand } from "../src/aeg-editor/aegCommands.ts";

test("创建音频剪辑只提交可见选中行的原有时间，由桌面端选择路径", async () => {
  const selection = {
    mediaID: "media",
    audioReady: true,
    events: [
      { id: "first", fields: { start: "0:00:01.20", end: "0:00:02.00" } },
      { id: "hidden", fields: { start: "0:00:00.00", end: "0:00:09.00" } },
      { id: "last", fields: { start: "0:00:04.50", end: "0:00:05.70" } },
    ],
    selectedEventIDs: new Set(["first", "hidden", "last"]),
    visibleEventIDs: new Set(["first", "last"]),
  };
  const calls = [];
  const failures = [];
  const dispose = registerAegAudioClipCommand({
    getSelection: () => selection,
    saveAudioClip: async (...args) => { calls.push(args); },
    reportFailure: error => failures.push(error),
  });
  try {
    assert.equal(aegCommandState("audio/save/clip").enabled, true);
    assert.equal(executeAegCommand("audio/save/clip"), true);
    await Promise.resolve();
    assert.deepEqual(calls, [["media", 1200, 5700]]);
    assert.deepEqual(failures, []);
    selection.audioReady = false;
    assert.equal(executeAegCommand("audio/save/clip"), false);
    selection.audioReady = true;
    selection.visibleEventIDs.clear();
    assert.equal(executeAegCommand("audio/save/clip"), false);
    assert.equal(calls.length, 1);
  } finally {
    dispose();
  }
});