// The database runs in this page as WebAssembly. Every call goes through one
// function that Go defines on the window object.

export interface DbError { Code: string; Message: string; Detail: string; Hint: string; Position: number }
export interface Result { Columns: string[] | null; Numeric: boolean[] | null; Rows: (string | null)[][] | null; Total: number; Tag: string; Plan: string; Ms: number }
export interface Reply { Results: Result[] | null; Error: DbError | null; Status: "I" | "T" | "E"; XID: number }
export interface Change { Page: string; Of: string; Full: boolean; Bytes: number }
export interface LogRecord { LSN: number; Size: number; Kind: string; XID: number; Durable: boolean; Changes: Change[] | null }
export interface Frame { Page: string; Of: string; Type: string; Used: boolean; Dirty: boolean; Recent: boolean }
export interface TreeNode { Page: number; Level: number; Keys: number; Used: number; First: string; Children: number[] | null }
export interface TreeIndex { Name: string; Table: string; Entries: number; Height: number; Nodes: TreeNode[]; More: number }
export interface OpenTx { Session: string; XID: number; Waiting: boolean }
export interface LabState {
  Log: LogRecord[] | null; LogEnd: number; Durable: number; Redo: number; Frames: Frame[]; Indexes: TreeIndex[] | null;
  Evictions: number; DiskWrites: number; DiskSyncs: number; Checkpoints: number; Open: OpenTx[] | null;
}
export interface Fate { Table: string; Row: string; Outcome: "kept" | "lost" | "restored"; XID: number; Why: string }
export interface CrashReport {
  Kept: number; Torn: number; Lost: number; Reordered: boolean; LogEnd: number; LogFound: number; Redo: number;
  Replayed: LogRecord[] | null; LostRecords: LogRecord[] | null; OpenTx: OpenTx[] | null; Committed: number[] | null; Fates: Fate[] | null; Ms: number;
}
export interface PlanNode {
  node: string; details?: Record<string, string>; rows: number; cost: number; subplan?: string;
  actual?: { rows: number; loops: number; ms: number; note?: string }; children?: PlanNode[];
}

declare global {
  interface Window {
    Go: new () => { importObject: WebAssembly.Imports; run(i: WebAssembly.Instance): Promise<void> };
    latchdb(method: string, ...args: (string | number)[]): Promise<string>;
  }
}

/** Returns the compressed engine: from the page itself in the single-file version, otherwise from the server. */
async function packed(): Promise<ReadableStream<Uint8Array<ArrayBuffer>>> {
  const inline = document.getElementById("latchdb-wasm");
  if (inline?.textContent) {
    const text = atob(inline.textContent);
    const bytes = new Uint8Array(text.length);
    for (let i = 0; i < text.length; i++) bytes[i] = text.charCodeAt(i);
    inline.remove();
    return new Blob([bytes]).stream();
  }
  const r = await fetch(`${import.meta.env.BASE_URL}latchdb.bin`);
  if (!r.ok || !r.body) throw new Error(`The database could not be loaded (HTTP ${r.status}).`);
  return r.body as ReadableStream<Uint8Array<ArrayBuffer>>;
}

export async function startEngine(seed: number): Promise<void> {
  if (!("DecompressionStream" in window)) throw new Error("This browser is too old. It needs support for DecompressionStream.");
  const stream = (await packed()).pipeThrough(new DecompressionStream("gzip"));
  const bytes = await new Response(stream).arrayBuffer();
  const go = new window.Go();
  const ready = new Promise<void>((done) => window.addEventListener("latchdb-ready", () => done(), { once: true }));
  const { instance } = await WebAssembly.instantiate(bytes, go.importObject);
  void go.run(instance);
  await ready;
  await window.latchdb("start", seed);
}

const call = async <T>(method: string, ...args: (string | number)[]): Promise<T> => JSON.parse(await window.latchdb(method, ...args)) as T;

export const exec = (session: string, sql: string) => call<Reply>("exec", session, sql);
export const getState = () => call<LabState>("state");
export const pullPlug = () => call<CrashReport>("pull");
