import { useEffect, useRef, useState } from "react";
import type { Frame, LabState, PlanNode, TreeIndex, TreeNode } from "./engine";

// --- query plan ---

function own(n: PlanNode): number {
  const below = (n.children ?? []).reduce((t, c) => t + (c.actual?.ms ?? 0), 0);
  return Math.max(0, (n.actual?.ms ?? 0) - below);
}

const count = (n: number) => Math.round(n).toLocaleString("en-US");

function PlanStep({ n, total }: { n: PlanNode; total: number }) {
  const share = total > 0 ? own(n) / total : 0;
  const a = n.actual;
  return (
    <li>
      <div className="plan-node">
        <p className="plan-title">{n.subplan ? `Subquery (${n.subplan}): ` : ""}{n.node}</p>
        {a && (
          <p className="plan-rows">
            {a.loops === 0 ? "never run" : <>
              {count(a.rows)} {a.rows === 1 ? "row" : "rows"}
              {a.loops > 1 && ` in ${count(a.loops)} runs`}, expected {count(n.rows * Math.max(1, a.loops))}
            </>}
          </p>
        )}
        {total > 0 && <div className="plan-time" title={`${own(n).toFixed(3)} ms in this step`}>
          <i style={{ width: `${Math.max(1, share * 100)}%` }} />
          <span>{Math.round(share * 100)}% of the time</span>
        </div>}
        {Object.entries(n.details ?? {}).map(([k, v]) => <p key={k} className="plan-detail">{k}: <code>{v}</code></p>)}
        {a?.note && <p className="plan-detail">{a.note}</p>}
      </div>
      {n.children && <ul>{n.children.map((c, i) => <PlanStep key={i} n={c} total={total} />)}</ul>}
    </li>
  );
}

function PlanView({ plan }: { plan: PlanNode | null }) {
  if (!plan) return <p className="empty">Run a SELECT, INSERT, UPDATE or DELETE to see how it was carried out.</p>;
  return (
    <>
      <p className="lead">Rows flow from the innermost steps outwards. Compare the rows that came with what the optimizer expected.</p>
      <ul className="plan" data-testid="plan"><PlanStep n={plan} total={plan.actual?.ms ?? 0} /></ul>
    </>
  );
}

// --- index pages ---

function Leaf({ n, fresh }: { n: TreeNode; fresh: boolean }) {
  return (
    <li className={`node${fresh ? " fresh" : ""}`} title={`Page ${n.Page}: ${n.Keys} keys, ${n.Used}% full, first key ${n.First || "none"}`}>
      <div className="fill"><i style={{ height: `${n.Used}%` }} /></div>
      <b>{n.Page}</b>
      <span>{n.Keys === 1 ? "1 key" : `${n.Keys} keys`}</span>
      <span className="key">{n.First}</span>
    </li>
  );
}

function TreeView({ indexes, onInsert, busy }: { indexes: TreeIndex[]; onInsert(): void; busy: boolean }) {
  const [name, setName] = useState("parcels_pkey");
  const ix = indexes.find((i) => i.Name === name) ?? indexes[0];
  // Pages that were not there at the last look are new, which means a split.
  const known = useRef<{ name: string; pages: Set<number> }>({ name: "", pages: new Set() });
  const [fresh, setFresh] = useState<Set<number>>(new Set());
  const pages = ix?.Nodes.map((n) => n.Page).join();
  useEffect(() => {
    if (!ix) return;
    const now = new Set(ix.Nodes.map((n) => n.Page));
    if (known.current.name === ix.Name) {
      const added = [...now].filter((p) => !known.current.pages.has(p));
      if (added.length > 0) setFresh(new Set(added));
    } else setFresh(new Set());
    known.current = { name: ix.Name, pages: now };
  }, [ix?.Name, pages]);
  if (!ix) return <p className="empty">There is no table with an index. Create one with a primary key.</p>;
  const levels: TreeNode[][] = [];
  for (const n of ix.Nodes) (levels[ix.Height - 1 - n.Level] ??= []).push(n);
  return (
    <>
      <div className="tree-tools">
        <label>Index <select value={ix.Name} onChange={(e) => setName(e.target.value)}>{indexes.map((i) => <option key={i.Name}>{i.Name}</option>)}</select></label>
        <button type="button" onClick={onInsert} disabled={busy}>Insert 40 parcels</button>
      </div>
      <p className="lead" aria-live="polite">
        {ix.Entries} entries on {ix.Nodes.length + ix.More} {ix.Nodes.length + ix.More === 1 ? "page" : "pages"}, {ix.Height === 1 ? "one level" : `${ix.Height} levels`}.{" "}
        {fresh.size > 0 ? `A page was full and has split. New: ${[...fresh].map((p) => `page ${p}`).join(", ")}.` : "When a page is full, it splits in two."}
      </p>
      <div className="tree" data-testid="tree" tabIndex={0} aria-label={`Pages of ${ix.Name}`}>
        {levels.map((l, i) => (
          <ol key={i} className={i === levels.length - 1 ? "leaves" : "inner"}>{l.map((n) => <Leaf key={n.Page} n={n} fresh={fresh.has(n.Page)} />)}</ol>
        ))}
      </div>
      {ix.More > 0 && <p className="lead">{ix.More} more pages are not shown.</p>}
    </>
  );
}

// --- buffer pool ---

function PoolView({ s }: { s: LabState }) {
  const used = s.Frames.filter((f) => f.Used);
  const dirty = used.filter((f) => f.Dirty).length;
  return (
    <>
      <p className="lead">
        {used.length} of {s.Frames.length} frames hold a page, {dirty} of them changed since they were last written to disk (hatched).
        So far {s.Evictions} pages had to make room for others, and the disk saw {s.DiskWrites} writes and {s.DiskSyncs} syncs.
      </p>
      <ol className="pool" data-testid="pool">
        {s.Frames.map((f: Frame, i) => (
          <li key={i} className={!f.Used ? "free" : f.Dirty ? "dirty" : ""} title={f.Used ? `Page ${f.Page} of ${f.Of}, ${f.Type}${f.Dirty ? ", changed" : ""}${f.Recent ? ", used recently" : ""}` : "Empty frame"}>
            {f.Used ? <><b>{f.Page}</b><span>{f.Of.replaceAll("_", "_\u200b")}</span></> : <span>empty</span>}
          </li>
        ))}
      </ol>
    </>
  );
}

const tabs = [["plan", "Query plan"], ["tree", "Index pages"], ["pool", "Buffer pool"]] as const;
export type Tab = (typeof tabs)[number][0];

interface Props {
  tab: Tab;
  setTab(t: Tab): void;
  plan: PlanNode | null;
  state: LabState;
  onInsert(): void;
  inserting: boolean;
}

export function Inspector({ tab, setTab, plan, state, onInsert, inserting }: Props) {
  return (
    <section className="inspector" data-tour="inspector" aria-label="Inside the database">
      <div className="tabs" role="tablist">
        {tabs.map(([id, label], i) => (
          <button key={id} type="button" role="tab" id={`tab-${id}`} aria-selected={tab === id} aria-controls={`panel-${id}`} tabIndex={tab === id ? 0 : -1}
            onClick={() => setTab(id)}
            onKeyDown={(e) => {
              const d = e.key === "ArrowRight" ? 1 : e.key === "ArrowLeft" ? -1 : 0;
              if (d) {
                const next = tabs[(i + d + tabs.length) % tabs.length][0];
                setTab(next);
                document.getElementById(`tab-${next}`)?.focus();
              }
            }}>{label}</button>
        ))}
      </div>
      <div role="tabpanel" id={`panel-${tab}`} aria-labelledby={`tab-${tab}`} className="panel">
        {tab === "plan" && <PlanView plan={plan} />}
        {tab === "tree" && <TreeView indexes={state.Indexes ?? []} onInsert={onInsert} busy={inserting} />}
        {tab === "pool" && <PoolView s={state} />}
      </div>
    </section>
  );
}
