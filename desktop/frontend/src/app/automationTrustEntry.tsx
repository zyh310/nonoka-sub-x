import { createRoot } from "react-dom/client";
import { installWindowsTitlebar } from "../bridge/window.ts";
import { AutomationTrustWindow } from "./AutomationTrustWindow.tsx";
import { applyTheme, initialTheme } from "./theme.ts";

applyTheme(initialTheme());
void installWindowsTitlebar();
createRoot(document.getElementById("root")!).render(<AutomationTrustWindow token={location.hash.slice(1)} />);
