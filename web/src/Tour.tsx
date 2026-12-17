import { useEffect, useLayoutEffect, useRef, useState } from "react";

const stops = [
  { at: "strip", title: "This is a real database", text: "The page runs the LatchDB engine, compiled to WebAssembly, on a simulated disk. The paper strip is its write-ahead log: every change is printed here before it goes anywhere else." },
  { at: "sessions", title: "Type SQL", text: "Two sessions work on the same database. Run something in one of them and watch new records appear on the strip." },
  { at: "inspector", title: "Look inside", text: "See how a query was carried out, how index pages fill up and split, and which pages are in memory." },
  { at: "guides", title: "Follow an example", text: "Each one plays a short story step by step: a power cut, a lost update and write skew." },
  { at: "plug", title: "Pull the plug", text: "It cuts the power at once, even in the middle of a transaction. Then you can follow the recovery and see which rows survived, and why." },
];

export function Tour({ close }: { close(): void }) {
  const [i, setI] = useState(0);
  const [pos, setPos] = useState<{ top: number; left: number; box: DOMRect } | null>(null);
  const dialog = useRef<HTMLDivElement>(null);
  const stop = stops[i];

  useLayoutEffect(() => {
    const target = document.querySelector<HTMLElement>(`[data-tour="${stop.at}"]`);
    const place = () => {
      if (!target || !dialog.current) return;
      const box = target.getBoundingClientRect();
      const d = dialog.current.getBoundingClientRect();
      const below = box.bottom + 14 + d.height < innerHeight;
      const above = box.top - 14 - d.height > 0;
      setPos({
        box,
        top: below ? box.bottom + 14 : above ? box.top - 14 - d.height : Math.max(12, innerHeight - d.height - 12),
        left: Math.min(Math.max(12, box.left + box.width / 2 - d.width / 2), innerWidth - d.width - 12),
      });
    };
    target?.scrollIntoView({ block: "center" });
    place();
    dialog.current?.focus();
    addEventListener("resize", place);
    addEventListener("scroll", place, true);
    return () => {
      removeEventListener("resize", place);
      removeEventListener("scroll", place, true);
    };
  }, [stop]);

  useEffect(() => {
    const key = (e: KeyboardEvent) => e.key === "Escape" && close();
    addEventListener("keydown", key);
    return () => removeEventListener("keydown", key);
  }, [close]);

  return (
    <div className="tour">
      {pos && <div className="spot" style={{ top: pos.box.top - 6, left: pos.box.left - 6, width: pos.box.width + 12, height: pos.box.height + 12 }} />}
      <div className="tour-card" role="dialog" aria-modal="true" aria-labelledby="tour-h" ref={dialog} tabIndex={-1} style={pos ? { top: pos.top, left: pos.left } : { visibility: "hidden" }}>
        <h2 id="tour-h">{stop.title}</h2>
        <p>{stop.text}</p>
        <div className="actions">
          <button type="button" className="primary" onClick={() => (i + 1 < stops.length ? setI(i + 1) : close())}>{i + 1 < stops.length ? "Next" : "Start"}</button>
          {i > 0 && <button type="button" onClick={() => setI(i - 1)}>Back</button>}
          {i + 1 < stops.length && <button type="button" onClick={close}>Skip the tour</button>}
          <span className="hint">{i + 1} of {stops.length}</span>
        </div>
      </div>
    </div>
  );
}
