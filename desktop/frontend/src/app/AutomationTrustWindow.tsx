import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { WindowService } from "../../bindings/github.com/Ricori/nonoka-x/desktop/internal/app/index.js";
import "../ui/editor-window.css";
import "../ui/confirmation-dialog.css";
import "./automation-trust-window.css";

export function AutomationTrustWindow({ token }: { token: string }) {
  const [path, setPath] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const answering = useRef(false);
  const cancel = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    void WindowService.AutomationTrustPath(token).then(setPath, error => setError(String(error)));
  }, [token]);

  useLayoutEffect(() => {
    if (path && !busy) cancel.current?.focus();
  }, [path, busy]);

  const respond = useCallback(async (confirmed: boolean) => {
    if ((confirmed && !path) || answering.current) return;
    answering.current = true;
    setBusy(true);
    setError("");
    try {
      await WindowService.ResolveAutomationTrust(token, confirmed);
    } catch (error) {
      answering.current = false;
      setBusy(false);
      setError(error instanceof Error ? error.message : String(error));
    }
  }, [path, token]);

  useEffect(() => {
    const onEscape = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      event.preventDefault();
      void respond(false);
    };
    window.addEventListener("keydown", onEscape);
    return () => window.removeEventListener("keydown", onEscape);
  }, [respond]);

  return <>
    <header className="topbar automation-trust-titlebar">
      <div className="brand"><b>{"授予 Automation 脚本完整权限？"}</b></div>
    </header>
    <main className="automation-trust-content" role="dialog" aria-modal="true"
      aria-label="授予 Automation 脚本完整权限？"
      aria-describedby="automation-trust-summary automation-trust-path">
      <p className="automation-trust-summary" id="automation-trust-summary">此脚本及当前依赖将获得完整的文件、进程和 FFI 权限。</p>
      <code className="automation-trust-path" id="automation-trust-path">{path}</code>
      {error && <p className="automation-trust-error" role="alert">{error}</p>}
      <div className="automation-trust-actions">
        <button type="button" className="btn" ref={cancel} disabled={!path || busy}
          onClick={() => void respond(false)}>取消</button>
        <button type="button" className="btn primary" disabled={!path || busy}
          onClick={() => void respond(true)}>信任此脚本</button>
      </div>
    </main>
  </>;
}
