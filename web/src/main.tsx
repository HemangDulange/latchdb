import { createRoot } from "react-dom/client";
import { App } from "./App";
import "@fontsource/barlow/latin-400.css";
import "@fontsource/barlow/latin-600.css";
import "@fontsource/barlow-condensed/latin-600.css";
import "@fontsource/fragment-mono/latin-400.css";
import "./style.css";

createRoot(document.getElementById("root")!).render(<App />);
