import { useId } from "react";
import type { Reply, Result } from "./engine";
import { examples } from "./guides";

export interface SessionState {
  sql: string;
  ran: string;
  reply?: Reply;
  busy: boolean;
  waiting: boolean;
}

function Rows({ r }: { r: Result }) {
  if (!r.Columns) return <p className="tag">{r.Tag}</p>;
  const rows = r.Rows ?? [];
  return (
    <>
      <div className="table-scroll" tabIndex={0} aria-label="Query result">
        <table>
          <thead>
            <tr>{r.Columns.map((c, i) => <th key={i} className={r.Numeric?.[i] ? "num" : ""}>{c}</th>)}</tr>
          </thead>
          <tbody>
            {rows.map((row, i) => (
              <tr key={i}>{row.map((v, j) => <td key={j} className={`${r.Numeric?.[j] ? "num" : ""}${v === null ? " null" : ""}`}>{v ?? "NULL"}</td>)}</tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className="tag">
        {r.Total === 1 ? "1 row" : `${r.Total} rows`}
        {r.Total > rows.length && `, the first ${rows.length} are shown`} in {r.Ms.toFixed(2)} ms
      </p>
    </>
  );
}

/** Shows the line an error points to with a marker under the position. */
function ErrorBox({ e, sql }: { e: NonNullable<Reply["Error"]>; sql: string }) {
  let where = "";
  if (e.Position > 0) {
    const before = [...sql].slice(0, e.Position - 1).join("");
    const start = before.lastIndexOf("\n") + 1;
    const stop = sql.indexOf("\n", start);
    where = `${sql.slice(start, stop < 0 ? undefined : stop)}\n${" ".repeat(before.length - start)}^`;
  }
  return (
    <div className="error" role="alert">
      <p><strong>Error {e.Code}</strong> {e.Message}</p>
      {where && <pre>{where}</pre>}
      {e.Detail && <p>{e.Detail}</p>}
      {e.Hint && <p>{e.Hint}</p>}
    </div>
  );
}

const status = (s: SessionState) => {
  if (s.waiting) return "waiting for a row that the other session has changed";
  if (s.busy) return "running";
  if (s.reply?.Status === "E") return "transaction failed, roll it back";
  if (s.reply?.Status === "T") return s.reply.XID ? `in transaction ${s.reply.XID}` : "in a transaction";
  return "no open transaction";
};

interface Props {
  name: "A" | "B";
  s: SessionState;
  onChange(sql: string): void;
  onRun(): void;
}

export function Session({ name, s, onChange, onRun }: Props) {
  const id = useId();
  return (
    <section className="session" data-session={name} aria-labelledby={`${id}-h`}>
      <header>
        <h2 id={`${id}-h`}>Session {name}</h2>
        <p className={`status ${s.waiting ? "waits" : s.reply?.Status === "E" ? "bad" : s.reply?.Status === "T" ? "open" : ""}`} aria-live="polite">{status(s)}</p>
      </header>
      <textarea
        aria-label={`SQL for session ${name}`}
        value={s.sql}
        spellCheck={false}
        autoCapitalize="off"
        rows={Math.min(9, Math.max(4, s.sql.split("\n").length))}
        onChange={(e) => onChange(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) {
            e.preventDefault();
            onRun();
          }
        }}
      />
      <div className="actions">
        <button type="button" className="primary" onClick={onRun} disabled={s.busy || !s.sql.trim()}>Run</button>
        <label>
          <span className="sr">Example for session {name}</span>
          <select value="" onChange={(e) => onChange(examples[Number(e.target.value)].sql)}>
            <option value="" disabled>Load an example</option>
            {examples.map((x, i) => <option key={x.name} value={i}>{x.name}</option>)}
          </select>
        </label>
        <span className="hint">Ctrl+Enter runs it</span>
      </div>
      <div className="output">
        {s.reply?.Results?.map((r, i) => <Rows key={i} r={r} />)}
        {s.reply?.Error && <ErrorBox e={s.reply.Error} sql={s.ran} />}
        {!s.reply && !s.busy && <p className="tag">Results appear here.</p>}
      </div>
    </section>
  );
}
