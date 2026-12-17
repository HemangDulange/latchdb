// Compiles the engine to WebAssembly and puts it, compressed, next to Go's
// support script in public/.
import { execFileSync } from "node:child_process";
import { copyFileSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { gzipSync } from "node:zlib";

const root = join(import.meta.dirname, "..", "..");
const out = join(import.meta.dirname, "..", "public");
mkdirSync(out, { recursive: true });
const raw = join(out, "latchdb.wasm");
execFileSync("go", ["build", "-trimpath", "-ldflags=-s -w", "-o", raw, "./wasm"], {
  cwd: root,
  stdio: "inherit",
  env: { ...process.env, GOOS: "js", GOARCH: "wasm" },
});
const goroot = execFileSync("go", ["env", "GOROOT"], { encoding: "utf8" }).trim();
copyFileSync(join(goroot, "lib", "wasm", "wasm_exec.js"), join(out, "wasm_exec.js"));
const packed = gzipSync(readFileSync(raw), { level: 9 });
// Not named .gz, so that no server unpacks it on the way.
writeFileSync(join(out, "latchdb.bin"), packed);
rmSync(raw);
console.log(`latchdb.bin: ${(packed.length / 1024).toFixed(0)} kB`);
