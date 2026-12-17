import { useCallback, useEffect, useRef, useState } from "react";
import { exec, getState, pullPlug, startEngine, type CrashReport, type LabState, type PlanNode, type Reply } from "./engine";
import { guides, type Guide, type Level } from "./guides";
import { Inspector, type Tab } from "./Inspector";
import { LogStrip } from "./LogStrip";
import { Recovery, recoverySteps, type RecoveryStep } from "./Recovery";
import { Session, type SessionState } from "./Session";
import { Tour } from "./Tour";

// Storage can be missing or full; the page then just forgets.
const remember = (key: string, value: string) => { try { localStorage.setItem(`latchdb-${key}`, value); } catch { /* not important */ } };
const recall = (key: string) => { try { return localStorage.getItem(`latchdb-${key}`); } catch { return null; } };

type Name = "A" | "B";
type Theme = "light" | "dark";

const fresh = (sql: string): SessionState => ({ sql, ran: "", busy: false, waiting: false });
const startSQL = { A: "SELECT * FROM accounts ORDER BY id;", B: "SELECT * FROM doctors;" };

function Plug({ out, onPull, disabled }: { out: boolean; onPull(): void; disabled: boolean }) {
  return (
    <div className={`plug${out ? " out" : ""}`} data-tour="plug">
      <svg viewBox="0 0 150 70" aria-hidden="true">
        <rect className="socket" x="2" y="8" width="40" height="54" rx="5" />
        <path className="holes" d="M28 24h10M28 46h10" />
        <g className="plug-body">
          <path className="prongs" d="M36 24h16M36 46h16" />
          <path className="body" d="M52 14h22c13 0 23 9 23 21s-10 21-23 21H52z" />
          <path className="cable" d="M97 35h14c14 0 10 22 24 22h15" />
        </g>
      </svg>
      <button type="button" onClick={onPull} disabled={disabled}>Pull the plug</button>
    </div>
  );
}

export function App() {
  const [ready, setReady] = useState(false);
  const [failure, setFailure] = useState("");
  const [state, setState] = useState<LabState | null>(null);
  const [sessions, setSessions] = useState<Record<Name, SessionState>>({ A: fresh(startSQL.A), B: fresh(startSQL.B) });
  const [phoneSession, setPhoneSession] = useState<Name>("A");
  const [plan, setPlan] = useState<PlanNode | null>(null);
  const [tab, setTab] = useState<Tab>("plan");
  const [inserting, setInserting] = useState(false);
  const [theme, setTheme] = useState<Theme>(() => (recall("theme") as Theme | null) ?? (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light"));
  const [tour, setTour] = useState(false);

  const [guide, setGuide] = useState<Guide | null>(null);
  const [level, setLevel] = useState<Level>("snapshot");
  const [at, setAt] = useState(0); // steps of the guide that were started
  const [replies, setReplies] = useState<(Reply | undefined)[]>([]);

  const [crash, setCrash] = useState<{ report: CrashReport; steps: RecoveryStep[] } | null>(null);
  const [crashAt, setCrashAt] = useState(0);
  const [playing, setPlaying] = useState(false);
  const life = useRef(0); // grows with each crash, so that late answers are dropped

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
  }, [theme]);

  const refresh = useCallback(async () => {
    const s = await getState();
    setState(s);
    setSessions((all) => {
      const next = { ...all };
      for (const n of ["A", "B"] as const) {
        const waiting = all[n].busy && !!s.Open?.some((t) => t.Session === n && t.Waiting);
        if (waiting !== all[n].waiting) next[n] = { ...all[n], waiting };
      }
      return next;
    });
  }, []);

  const started = useRef(false);
  useEffect(() => {
    if (started.current) return;
    started.current = true;
    startEngine(Date.now() % 1_000_000)
      .then(refresh)
      .then(() => {
        setReady(true);
        if (!recall("toured")) setTour(true);
      })
      .catch((e: unknown) => setFailure(e instanceof Error ? e.message : String(e)));
  }, [refresh]);

  const patch = (n: Name, p: Partial<SessionState>) => setSessions((all) => ({ ...all, [n]: { ...all[n], ...p } }));

  const run = useCallback(async (n: Name, sql: string): Promise<Reply | undefined> => {
    const born = life.current;
    patch(n, { sql, ran: sql, busy: true, waiting: false });
    setPhoneSession(n);
    // If the answer takes long, the session is probably waiting for the other.
    const peek = setTimeout(() => void refresh(), 60);
    const reply = await exec(n, sql);
    clearTimeout(peek);
    if (born !== life.current) return undefined;
    patch(n, { reply, busy: false, waiting: false });
    const json = reply.Results?.findLast((r) => r.Plan)?.Plan;
    if (json) setPlan(JSON.parse(json) as PlanNode);
    await refresh();
    return reply;
  }, [refresh]);

  // --- guides ---

  const steps = guide?.steps(level) ?? [];
  const startGuide = async (g: Guide | null, l: Level) => {
    for (const n of ["A", "B"] as const) await exec(n, "ROLLBACK");
    if (g) await exec("setup", g.reset);
    setGuide(g);
    setLevel(l);
    setAt(0);
    setReplies([]);
    setSessions({ A: fresh(g ? "" : startSQL.A), B: fresh(g ? "" : startSQL.B) });
    await refresh();
  };
  const next = async () => {
    const i = at;
    const s = steps[i];
    setAt(i + 1);
    const reply = await run(s.who, s.sql);
    setReplies((all) => {
      const copy = [...all];
      copy[i] = reply;
      return copy;
    });
  };
  const nextWho = steps[at]?.who;
  const finished = guide !== null && at >= steps.length && !sessions.A.busy && !sessions.B.busy;
  const verdict = finished ? guide?.verdict?.(level, replies) : undefined;

  // --- crash ---

  const pull = async () => {
    life.current++;
    const report = await pullPlug();
    setCrash({ report, steps: recoverySteps(report) });
    setCrashAt(0);
    setPlaying(false);
    setSessions({ A: fresh(startSQL.A), B: fresh(startSQL.B) });
    setGuide(null);
    setPlan(null);
    await refresh();
    scrollTo({ top: 0 });
  };
  useEffect(() => {
    if (!playing || !crash) return;
    if (crashAt >= crash.steps.length - 1) {
      setPlaying(false);
      return;
    }
    // Text needs time to read; a row of similar records does not.
    const t = setTimeout(() => setCrashAt(crashAt + 1), crash.steps[crashAt].reading > 0 ? Math.max(250, 4000 / crash.steps.length) : 2600);
    return () => clearTimeout(t);
  }, [playing, crash, crashAt]);

  const insertMore = async () => {
    setInserting(true);
    await exec("loader", "INSERT INTO parcels SELECT 'parcel ' || substr((1000000 + (g + n) * 7919 % 100003)::text, 2) || ' from the north depot, shelf ' || (g % 40)::text, g FROM generate_series(1, 40) g, (SELECT count(*) AS n FROM parcels) c");
    await refresh();
    setInserting(false);
  };

  if (failure) return <main className="boot"><h1>LatchDB crash lab</h1><p role="alert">{failure}</p></main>;
  if (!ready || !state) return <main className="boot"><h1>LatchDB crash lab</h1><p>Starting the database in your browser.</p></main>;

  return (
    <>
      <header className="top">
        <div>
          <h1>LatchDB crash lab</h1>
          <p>A real database runs in this page. Give it work, cut the power and watch it recover.</p>
        </div>
        <div className="actions">
          <button type="button" onClick={() => setTour(true)}>Take the tour</button>
          <button type="button" onClick={() => { const t = theme === "dark" ? "light" : "dark"; setTheme(t); remember("theme", t); }}>{theme === "dark" ? "Light theme" : "Dark theme"}</button>
          <a href="https://github.com/HemangDulange/latchdb">Source code</a>
        </div>
      </header>

      <div className="bench" data-tour="strip">
        <LogStrip
          records={crash ? crash.report.Replayed ?? [] : state.Log ?? []}
          crash={crash ? { lost: crash.report.LostRecords ?? [], reading: crash.steps[crashAt].reading, redo: crash.report.Redo } : undefined}
        />
        <Plug out={!!crash && crashAt < crash.steps.length - 1} onPull={() => void pull()} disabled={!!crash} />
      </div>

      <main>
        {crash ? (
          <Recovery report={crash.report} steps={crash.steps} at={crashAt} playing={playing} go={(i) => { setPlaying(false); setCrashAt(i); }}
            play={() => setPlaying(!playing)} close={() => setCrash(null)} />
        ) : (
          <>
            <section className="guides" data-tour="guides" aria-label="Examples to follow">
              <div className="guide-picker">
                <span>Follow an example:</span>
                {guides.map((g) => <button key={g.id} type="button" aria-pressed={guide?.id === g.id} onClick={() => void startGuide(g, level)}>{g.name}</button>)}
                {guide && <button type="button" className="plain" onClick={() => void startGuide(null, level)}>Stop the example</button>}
              </div>
              {guide && (
                <div className="guide" data-testid="guide">
                  <p>{guide.intro}</p>
                  {guide.levels && (
                    <fieldset>
                      <legend>Isolation level</legend>
                      {(["snapshot", "serializable"] as const).map((l) => (
                        <label key={l}><input type="radio" name="level" checked={level === l} onChange={() => void startGuide(guide, l)} /> {l === "snapshot" ? "Snapshot" : "Serializable"}</label>
                      ))}
                    </fieldset>
                  )}
                  <ol>{steps.slice(0, at).map((s, i) => <li key={i} className={i === at - 1 ? "now" : ""}>{s.say}</li>)}</ol>
                  {at < steps.length && <button type="button" className="primary" disabled={nextWho && sessions[nextWho].busy} onClick={() => void next()}>{at === 0 ? "First step" : "Next step"}, in session {nextWho}</button>}
                  {finished && guide.endsWithPlug && <button type="button" className="primary" onClick={() => void pull()}>Pull the plug</button>}
                  {verdict && <p className={`verdict ${verdict.good ? "good" : "broken"}`} data-testid="verdict">{verdict.text}</p>}
                </div>
              )}
            </section>
            <div className="work">
              <div className="sessions" data-tour="sessions" data-phone={phoneSession}>
                <div className="session-switch" role="group" aria-label="Session to show">
                  {(["A", "B"] as const).map((n) => <button key={n} type="button" aria-pressed={phoneSession === n} onClick={() => setPhoneSession(n)}>Session {n}{sessions[n].waiting ? ", waiting" : ""}</button>)}
                </div>
                {(["A", "B"] as const).map((n) => <Session key={n} name={n} s={sessions[n]} onChange={(sql) => patch(n, { sql })} onRun={() => void run(n, sessions[n].sql)} />)}
              </div>
              <Inspector tab={tab} setTab={setTab} plan={plan} state={state} onInsert={() => void insertMore()} inserting={inserting} />
            </div>
          </>
        )}
      </main>
      {tour && <Tour close={() => { setTour(false); remember("toured", "yes"); scrollTo({ top: 0 }); }} />}
    </>
  );
}
