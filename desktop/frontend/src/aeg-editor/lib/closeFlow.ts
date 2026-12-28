import { backHome, captureEditorSession, isCurrentEditorSession } from "../session.ts";
import { flushSave, saveStore, suspendAutosave } from "../store/saveStore.ts";
import { modalStore, toast } from "../store/uiStore.ts";
import { desktopWindows } from "../../bridge/windows.ts";

let pendingOpen: ((resumeAutosave: () => void) => void) | undefined;
let resumeAfterPrompt: (() => void) | undefined;

export function beforeOpeningBackup(open: (resumeAutosave: () => void) => void) {
  const state = saveStore.get();
  if (!state.dirty && !state.saving && !state.conflicted) return open(suspendAutosave());
  pendingOpen = open;
  showClosePrompt();
}

function finishClose() {
  const next = pendingOpen;
  const resume = resumeAfterPrompt;
  pendingOpen = undefined;
  resumeAfterPrompt = undefined;
  modalStore.set({ closeOpen: false });
  if (next) next(resume ?? suspendAutosave());
  else backHome();
}

let closeRequestGeneration = 0;

export function requestAegClose() {
  pendingOpen = undefined;
  showClosePrompt();
}

function showClosePrompt() {
  const state = saveStore.get();
  if (!state.dirty && !state.saving && !state.conflicted) {
    closeRequestGeneration++;
    backHome();
    return;
  }
  if (modalStore.get().closeOpen) return;
  closeRequestGeneration++;
  resumeAfterPrompt = suspendAutosave();
  modalStore.set({ closeOpen: true });
}

export function cancelClose() {
  pendingOpen = undefined;
  resumeAfterPrompt?.();
  resumeAfterPrompt = undefined;
  closeRequestGeneration++;
  modalStore.set({ closeOpen: false });
  void desktopWindows.cancelQuit();
}

export function discardAndClose() {
  closeRequestGeneration++;
  finishClose();
}

export async function saveAndClose() {
  if (!modalStore.get().closeOpen) return;
  const generation = closeRequestGeneration;
  const identity = captureEditorSession();
  const result = await flushSave();
  if (generation !== closeRequestGeneration || !modalStore.get().closeOpen || !isCurrentEditorSession(identity)) return;
  if (result.kind === "conflict" || saveStore.get().conflicted) {
    toast("文档版本冲突；未提交的改动仍在当前会话中", true);
    return;
  }
  if (result.kind === "failed" || result.kind === "cancelled" || saveStore.get().dirty || saveStore.get().saving) {
    toast(result.kind === "cancelled" ? "保存已取消，仍有未提交改动" : "保存失败，仍有未保存更改", true);
    return;
  }
  if (result.kind !== "saved" && result.kind !== "unchanged") return;
  closeRequestGeneration++;
  finishClose();
}
