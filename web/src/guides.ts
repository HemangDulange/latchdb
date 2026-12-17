import type { Reply } from "./engine";

export type Level = "snapshot" | "serializable";

export interface Step {
  who: "A" | "B";
  sql: string;
  say: string;
}

export interface Guide {
  id: string;
  name: string;
  intro: string;
  /** Puts the sample rows back to what the guide expects. */
  reset: string;
  steps: (level: Level) => Step[];
  verdict?: (level: Level, replies: (Reply | undefined)[]) => { good: boolean; text: string };
  endsWithPlug?: boolean;
  levels: boolean;
}

const begin = (level: Level) => `BEGIN ISOLATION LEVEL ${level === "serializable" ? "SERIALIZABLE" : "REPEATABLE READ"};`;
const last = (r?: Reply) => r?.Results?.at(-1)?.Rows?.[0]?.[0];

export const guides: Guide[] = [
  {
    id: "power-cut",
    name: "Power cut",
    levels: false,
    intro: "One row is committed, another one is not. Then the power fails.",
    reset: "DELETE FROM accounts WHERE id > 4; UPDATE accounts SET balance = 100 WHERE id = 1",
    steps: () => [
      { who: "A", sql: "INSERT INTO accounts VALUES (5, 'Katherine', 500);", say: "Session A adds a row. Outside of a transaction, every statement commits by itself. Its log record is synced to disk before the answer appears." },
      { who: "A", sql: "BEGIN;\nINSERT INTO accounts VALUES (6, 'Alan', 900);\nUPDATE accounts SET balance = 0 WHERE id = 1;", say: "Now A starts a transaction, adds Alan and empties Ada's account, but does not commit. On the log strip, the new records are hatched: they are only in memory." },
      { who: "A", sql: "SELECT * FROM accounts ORDER BY id;", say: "Session A sees its own changes. Nobody else does. Now pull the plug." },
    ],
    endsWithPlug: true,
  },
  {
    id: "lost-update",
    name: "Lost update",
    levels: true,
    intro: "Two sessions read the same balance and both add money to what they have read. One deposit must not swallow the other.",
    reset: "DELETE FROM accounts WHERE id = 1; INSERT INTO accounts VALUES (1, 'Ada', 100)",
    steps: (level) => [
      { who: "A", sql: `${begin(level)}\nSELECT balance FROM accounts WHERE id = 1;`, say: "Session A reads Ada's balance: 100." },
      { who: "B", sql: `${begin(level)}\nSELECT balance FROM accounts WHERE id = 1;`, say: "Session B reads the same 100." },
      { who: "A", sql: "UPDATE accounts SET balance = 100 + 10 WHERE id = 1;", say: "A deposits 10 and writes 110." },
      { who: "B", sql: "UPDATE accounts SET balance = 100 + 50 WHERE id = 1;", say: "B deposits 50 and wants to write 150. A has changed the row but not committed, so B has to wait." },
      { who: "A", sql: "COMMIT;", say: "A commits. B wakes up and finds that the row is no longer the one it has read." },
      { who: "B", sql: "ROLLBACK;", say: "B got error 40001. If the write had gone through, A's 10 would be gone. B can start again and will then read 110." },
      { who: "A", sql: "SELECT balance FROM accounts WHERE id = 1;", say: "The balance shows A's deposit." },
    ],
    verdict: (_, r) => {
      const v = last(r[6]);
      return v === "110"
        ? { good: true, text: "No update was lost. Both isolation levels prevent this one, because two transactions wrote to the same row." }
        : { good: false, text: `The balance is ${v}. Was the row changed by hand in between?` };
    },
  },
  {
    id: "write-skew",
    name: "Write skew",
    levels: true,
    intro: "Two doctors are on call and at least one must stay. Each checks that the other one is there and signs off.",
    reset: "UPDATE doctors SET on_call = true",
    steps: (level) => [
      { who: "A", sql: `${begin(level)}\nSELECT count(*) FROM doctors WHERE on_call;`, say: "Amira, in session A, sees that 2 doctors are on call." },
      { who: "B", sql: `${begin(level)}\nSELECT count(*) FROM doctors WHERE on_call;`, say: "Bruno, in session B, also sees 2." },
      { who: "A", sql: "UPDATE doctors SET on_call = false WHERE name = 'Amira';", say: "One can go, so Amira signs off." },
      { who: "B", sql: "UPDATE doctors SET on_call = false WHERE name = 'Bruno';", say: "Bruno does the same. He writes to a different row, so nobody has to wait." },
      { who: "A", sql: "COMMIT;", say: "Amira's transaction commits." },
      { who: "B", sql: "COMMIT;", say: level === "serializable"
          ? "Bruno's commit is checked: Amira has changed rows that he had read, so his decision may be wrong. It fails with error 40001."
          : "Bruno's commit goes through as well. Under snapshot isolation only writes to the same row are a conflict." },
      { who: "A", sql: "SELECT count(*) FROM doctors WHERE on_call;", say: "How many are left?" },
    ],
    verdict: (level, r) => {
      const v = last(r[6]);
      if (v === "0") return { good: false, text: "Nobody is on call. Each transaction was right by itself, but together they broke the rule. Try it again with Serializable." };
      if (v === "1") return { good: true, text: "One doctor is still on call. Serializable caught what snapshot isolation lets through." };
      return { good: level === "serializable", text: `${v} doctors are on call.` };
    },
  },
];

export const examples: { name: string; sql: string }[] = [
  { name: "Look at a table", sql: "SELECT * FROM accounts ORDER BY id;" },
  { name: "Join and group", sql: "SELECT a.owner, count(*) AS parcels, round(avg(p.weight)) AS average\nFROM accounts a JOIN parcels p ON length(p.code) % 4 + 1 = a.id\nGROUP BY a.owner ORDER BY parcels DESC;" },
  { name: "Use an index", sql: "SELECT * FROM parcels WHERE code < 'parcel 01'\nORDER BY code LIMIT 5;" },
  { name: "Find who earns above average", sql: "SELECT owner, balance FROM accounts\nWHERE balance > (SELECT avg(balance) FROM accounts);" },
  { name: "Create a table", sql: "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL);\nINSERT INTO notes VALUES (1, 'first'), (2, 'second');\nSELECT * FROM notes;" },
  { name: "Make a mistake", sql: "SELECT owner, balence FROM accounts;" },
];
