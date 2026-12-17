// Joins the built page into one HTML file that works by double-clicking it.
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const dist = join(import.meta.dirname, "..", "dist");
const read = (name) => readFileSync(join(dist, name), "utf8");
// Inside of a script element only this sequence needs care.
const safe = (js) => js.replaceAll("</script", "<\\/script");

let html = read("index.html");
const replace = (pattern, fn) => {
  let n = 0;
  html = html.replace(pattern, (...m) => {
    n++;
    return fn(...m);
  });
  if (n === 0) throw new Error(`nothing in index.html matches ${pattern}`);
};
let modules = "";
replace(/<script type="module"[^>]*src="[^"]*\/(assets\/[^"]+\.js)"[^>]*><\/script>/g, (_, file) => {
  modules += `<script type="module">${safe(read(file))}</script>\n`;
  return "";
});
replace(/<link rel="stylesheet"[^>]*href="[^"]*\/(assets\/[^"]+\.css)"[^>]*>/g, (_, file) => `<style>${read(file)}</style>`);
replace(/<script src="[^"]*wasm_exec\.js"><\/script>/, () => `<script>${safe(read("wasm_exec.js"))}</script>`);
const wasm = readFileSync(join(dist, "latchdb.bin")).toString("base64");
replace(/<\/body>/, () => `<script type="application/octet-stream" id="latchdb-wasm">${wasm}</script>\n${modules}</body>`);
if (/(src|href)="(?!data:|#|https:)/.test(html.replace(/<script[\s\S]*?<\/script>/g, ""))) throw new Error("the page still refers to other files");
writeFileSync(join(dist, "crash-lab.html"), html);
console.log(`crash-lab.html: ${(html.length / 1024 / 1024).toFixed(2)} MB`);
