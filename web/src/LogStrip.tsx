import { useEffect, useRef, useState } from "react";
import type { LogRecord } from "./engine";

const kinds: Record<string, string> = { pages: "page change", commit: "commit", abort: "rollback", checkpoint: "checkpoint" };

/** Lets long names break after an underscore. */
const breakable = (name: string) => name.replaceAll("_", "_\u200b");

/** The bar's height shows the size of a record on a logarithmic scale. */
const height = (bytes: number) => Math.round(Math.min(1, Math.max(0.12, (Math.log2(bytes) - 4) / 9)) * 100);

const title = (r: LogRecord) =>
  r.Kind === "commit" || r.Kind === "abort" ? `${kinds[r.Kind]} ${r.XID}` : r.Kind === "pages" ? [...new Set((r.Changes ?? []).map((c) => c.Of))].join(", ") : kinds[r.Kind] ?? r.Kind;

function Details({ r, lost }: { r: LogRecord; lost: boolean }) {
  return (
    <p className="record-details">
      <strong>{title(r)}</strong>, {r.Size} bytes at position {r.LSN}.{" "}
      {lost ? "It never reached the disk." : r.Durable ? "It is on disk." : "It is only in memory so far."}
      {(r.Changes ?? []).map((c, i) => (
        <span key={i}> Page {c.Page} of {c.Of}: {c.Full ? "a full copy" : "the changes"}, {c.Bytes} bytes.</span>
      ))}
    </p>
  );
}

interface Props {
  records: LogRecord[];
  /** While recovery is shown: records that were torn off and how many have been replayed. */
  crash?: { lost: LogRecord[]; reading: number; redo: number };
}

export function LogStrip({ records, crash }: Props) {
  const scroller = useRef<HTMLDivElement>(null);
  const [picked, setPicked] = useState<number | null>(null);
  const end = records.at(-1)?.LSN;
  const reading = crash && crash.reading > 0 ? Math.min(crash.reading, records.length) - 1 : -1;

  useEffect(() => {
    const s = scroller.current;
    if (!s) return;
    if (reading >= 0) {
      const el = s.querySelector<HTMLElement>(`[data-i="${reading}"]`);
      if (el) s.scrollTo({ left: reading === records.length - 1 ? s.scrollWidth : el.offsetLeft - s.clientWidth / 2 });
    } else s.scrollTo({ left: s.scrollWidth });
  }, [end, reading, crash, records.length]);

  const all = [...records, ...(crash?.lost ?? [])];
  const shown = all.find((r) => r.LSN === picked);
  const firstPending = records.findIndex((r) => !r.Durable);
  const bar = (r: LogRecord, i: number, lost: boolean) => (
    <li key={r.LSN} data-i={i} className={i === reading ? "reading" : reading >= 0 && i < reading ? "read" : ""}>
      {i === firstPending && !lost && <span className="sync-mark">synced up to here</span>}
      <button
        type="button"
        className={`bar ${r.Kind}${r.Durable && !lost ? "" : " pending"}`}
        aria-pressed={picked === r.LSN}
        aria-label={`${title(r)}, ${r.Size} bytes${lost ? ", lost" : r.Durable ? "" : ", only in memory"}`}
        onClick={() => setPicked(picked === r.LSN ? null : r.LSN)}
      >
        <i style={{ height: `${height(r.Size)}%` }} />
        <span>{breakable(title(r))}</span>
      </button>
    </li>
  );

  return (
    <div className="strip-wrap">
      <div className={`strip${crash ? " torn" : ""}`} ref={scroller} tabIndex={0} aria-label="Write-ahead log">
        <ol className="paper">{records.map((r, i) => bar(r, i, false))}</ol>
        {crash && crash.lost.length > 0 && <ol className="paper scrap">{crash.lost.map((r, i) => bar(r, records.length + i, true))}</ol>}
      </div>
      {shown ? (
        <Details r={shown} lost={!!crash?.lost.includes(shown)} />
      ) : (
        <p className="record-details quiet">
          {crash
            ? crash.lost.length > 0
              ? "The strip was torn at the last record that had reached the disk completely. Choose a record to see what it changed."
              : "The whole log had reached the disk, so nothing was torn off."
            : "The log since the last checkpoint. Each bar is a record, and taller ones are larger. Hatched records are only in memory. Choose one to see what it changes."}
        </p>
      )}
    </div>
  );
}
