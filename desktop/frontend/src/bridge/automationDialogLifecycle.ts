export interface AutomationDialogRunState {
  pendingRuns: ReadonlySet<string>;
  pendingMenuQueries?: ReadonlySet<string>;
  cancelRequestedRuns: ReadonlySet<string>;
  dialogRequests: Readonly<Record<string, string>>;
}

export function canRespondToAutomationDialog(runId: string, state: AutomationDialogRunState): boolean {
  return state.pendingRuns.has(runId) && !state.cancelRequestedRuns.has(runId);
}

export function canRespondToAutomationTextExtents(runId: string, state: AutomationDialogRunState): boolean {
  return canRespondToAutomationDialog(runId, state) || state.pendingMenuQueries?.has(runId) === true;
}

function sendIfActive<TResponse>(
  active: boolean,
  runId: string,
  requestId: string,
  response: TResponse,
  send: (runId: string, requestId: string, response: TResponse) => Promise<void>,
): Promise<void> {
  if (!active) return Promise.resolve();
  try {
    return Promise.resolve(send(runId, requestId, response));
  } catch (error) {
    return Promise.reject(error);
  }
}

export function respondToAutomationDialogIfActive<TResponse>(
  runId: string,
  requestId: string,
  response: TResponse,
  state: AutomationDialogRunState,
  send: (runId: string, requestId: string, response: TResponse) => Promise<void>,
): Promise<void> {
  return sendIfActive(canRespondToAutomationDialog(runId, state) && state.dialogRequests[runId] === requestId,
    runId, requestId, response, send);
}

export function respondToAutomationTextExtentsIfActive<TResponse>(
  runId: string,
  requestId: string,
  response: TResponse,
  state: AutomationDialogRunState,
  send: (runId: string, requestId: string, response: TResponse) => Promise<void>,
): Promise<void> {
  return sendIfActive(canRespondToAutomationTextExtents(runId, state) && state.dialogRequests[runId] === requestId,
    runId, requestId, response, send);
}
