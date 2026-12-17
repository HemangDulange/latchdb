import type { CrashReport } from "./engine";

export interface RecoveryStep { title: string; text: string; reading: number }

const n = (count: number, one: string, many = `${one}s`) => `${count} ${count === 1 ? one : many}`;

/** Turns the report of a real recovery into steps to walk through. */
export function recoverySteps(r: CrashReport): RecoveryStep[] {
  const replayed = r.Replayed ?? [];
  const lost = r.LostRecords ?? [];
  const open = (r.OpenTx ?? []).filter((t) => t.XID);
  const disk = r.Kept + r.Torn + r.Lost;
  const steps: RecoveryStep[] = [
    {
      title: "The power fails",
      reading: 0,
      text: `Everything in memory is gone: the buffer pool, the sessions and ${lost.length ? `${n(lost.length, "log record")} that had not been synced` : "nothing from the log, as all of it was on disk"}. ` +
        (disk ? `The disk had ${n(disk, "write")} in its own cache. It finished ${r.Kept}, lost ${r.Lost} and left ${r.Torn} half done.` : "The disk itself had nothing left to write."),
    },
    { title: "Read the control file", reading: 0, text: `It says where to start: position ${r.Redo}. Every change before that point is already in the data files, because a checkpoint wrote it there.` },
    {
      title: "Find the end of the log",
      reading: 0,
      text: `Each record has a checksum and knows its own position. Reading stops at ${r.LogFound}, the first place without a whole record` +
        (r.LogEnd > r.LogFound ? `, ${r.LogEnd - r.LogFound} bytes short of where the log was in memory.` : "."),
    },
  ];
  // Many records are replayed in groups, so that nobody has to click a hundred times.
  const group = Math.ceil(replayed.length / 24);
  for (let i = 0; i < replayed.length; i += group) {
    const recs = replayed.slice(i, i + group);
    const pages = recs.flatMap((rec) => rec.Changes ?? []);
    const full = pages.filter((c) => c.Full).length;
    const names = [...new Set(pages.map((c) => c.Of))].join(", ");
    const commits = recs.filter((rec) => rec.Kind === "commit").map((rec) => rec.XID);
    const aborts = recs.filter((rec) => rec.Kind === "abort").map((rec) => rec.XID);
    const diffs = pages.length - full;
    steps.push({
      title: group === 1 ? `Replay record ${i + 1} of ${replayed.length}` : `Replay records ${i + 1} to ${i + recs.length} of ${replayed.length}`,
      reading: i + recs.length,
      text: [
        commits.length ? `Commit of transaction ${commits.join(", ")}: from now on its rows count.` : "",
        aborts.length ? `Transaction ${aborts.join(", ")} was rolled back.` : "",
        pages.length ? `Pages of ${names}:` : "",
        full ? `${n(full, "page is", "pages are")} restored from a full copy, so it does not matter whether the one on disk was torn.` : "",
        diffs ? `${n(diffs, "change is", "changes are")} applied on top.` : "",
      ].filter(Boolean).join(" "),
    });
  }
  steps.push({
    title: "Decide which transactions count",
    reading: replayed.length,
    text: `${r.Committed?.length ? `Committed since the checkpoint: ${r.Committed.join(", ")}. ` : "No transaction committed since the last checkpoint. "}` +
      (open.length
        ? `${open.map((t) => `Transaction ${t.XID} of session ${t.Session}`).join(" and ")} ${open.length === 1 ? "has" : "have"} no commit record and ${open.length === 1 ? "counts" : "count"} as rolled back. Nothing has to be undone for that.`
        : "No transaction was left open."),
  });
  steps.push({ title: "Open for business", reading: replayed.length, text: `Recovery took ${r.Ms.toFixed(1)} ms in this browser. A new checkpoint makes sure that it need not be repeated.` });
  return steps;
}

interface Props {
  report: CrashReport;
  steps: RecoveryStep[];
  at: number;
  playing: boolean;
  go(to: number): void;
  play(): void;
  close(): void;
}

const outcomes = { lost: "Gone", restored: "Back to before", kept: "Kept" };

export function Recovery({ report, steps, at, playing, go, play, close }: Props) {
  const s = steps[at];
  const done = at === steps.length - 1;
  const fates = report.Fates ?? [];
  const shown = [...fates.filter((f) => f.Outcome !== "kept"), ...fates.filter((f) => f.Outcome === "kept").sort((a, b) => b.XID - a.XID).slice(0, 8)];
  return (
    <section className="recovery" aria-labelledby="recovery-h" data-testid="recovery">
      <h2 id="recovery-h">{s.title}</h2>
      <div className="progress" role="progressbar" aria-valuemin={1} aria-valuemax={steps.length} aria-valuenow={at + 1} aria-label="Recovery"><i style={{ width: `${((at + 1) / steps.length) * 100}%` }} /></div>
      <p className={`recovery-text${done ? " last" : ""}`} aria-live="polite">{s.text}</p>
      <div className="actions">
        {!done && <button type="button" className="primary" onClick={() => go(at + 1)}>Next step</button>}
        {!done && <button type="button" onClick={play}>{playing ? "Pause" : "Play"}</button>}
        {!done && <button type="button" onClick={() => go(steps.length - 1)}>Skip to the result</button>}
        {done && <button type="button" className="primary" onClick={close}>Back to the database</button>}
        {at > 0 && <button type="button" onClick={() => go(at - 1)}>Previous step</button>}
      </div>
      {done && (
        <>
          <h3>What became of the rows</h3>
          <div className="table-scroll" tabIndex={0} aria-label="What became of the rows">
            <table className="fates" data-testid="fates">
              <thead><tr><th>Outcome</th><th>Row</th><th>Why</th></tr></thead>
              <tbody>
                {shown.map((f, i) => (
                  <tr key={i} className={f.Outcome}>
                    <td>{outcomes[f.Outcome]}</td>
                    <td><span className="of">{f.Table}</span> {f.Row}</td>
                    <td>{f.Why}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {fates.length > shown.length && <p className="tag">{fates.length - shown.length} more rows were kept.</p>}
        </>
      )}
    </section>
  );
}
