// Puts plans and attacks into everyday words. The words come from what will run, never from the AI's description of it.
// It only describes SQL it recognises in full. For anything else it points to the SQL.

const tidy = sql => sql.replace(/\s+/g, " ").trim().replace(/;$/, "").replace(/"([a-z_][a-z0-9_]*)"/g, "$1").replace(/\bpublic\.(?=[a-z_])/g, "");
const N = "[a-z_][a-z0-9_]*";
const re = s => new RegExp(`^${s.replace(/@/g, `(${N})`)}$`);
const big = n => n >= 1e6 ? `${n / 1e6} million` : n.toLocaleString("en");
const list = a => a.length < 2 ? a.join("") : `${a.slice(0, -1).join(", ")} and ${a.at(-1)}`;

// outside gives the text with everything in quotes or brackets blanked out, so searches see only the top level.
function outside(s) {
  let depth = 0, quoted = false, out = "";
  for (const c of s) {
    if (c === "'") quoted = !quoted;
    if (!quoted && c === ")") depth--;
    out += quoted || depth > 0 || c === "'" ? "_" : c;
    if (!quoted && c === "(") depth++;
  }
  return out;
}
function split(s) {
  const top = outside(s), out = [];
  let from = 0;
  for (let i = 0; i <= s.length; i++) if (i === s.length || top[i] === ",") { out.push(s.slice(from, i).trim()); from = i + 1; }
  return out;
}

// ---------- plans ----------

const later = "for new and changed rows only. Rows already there are not checked yet";
const at_once = "and check every row at once";
const actions = [
  [re(`ADD CONSTRAINT ${N} FOREIGN KEY \\(@\\) REFERENCES @(?: \\(${N}\\))? NOT VALID`), (t, col, to) => `Link ${t}.${col} to ${to}, ${later}`],
  [re(`ADD CONSTRAINT ${N} FOREIGN KEY \\(@\\) REFERENCES @(?: \\(${N}\\))?`), (t, col, to) => `Link ${t}.${col} to ${to} ${at_once}`],
  [re(`ADD CONSTRAINT ${N} CHECK \\(@ IS NOT NULL\\) NOT VALID`), (t, col) => `Require ${t}.${col}, ${later}`],
  [re(`ADD CONSTRAINT ${N} CHECK \\((.+)\\) NOT VALID`), (t, rule) => `Add the rule “${rule}” to ${t}, ${later}`],
  [re(`ADD CONSTRAINT ${N} CHECK \\((.+)\\)`), (t, rule) => `Add the rule “${rule}” to ${t} ${at_once}`],
  [re(`ADD CONSTRAINT ${N} UNIQUE \\(([^()]+)\\)`), (t, cols) => `Require ${t} (${cols}) to be unique. This blocks the table until every row is checked`],
  [re(`ADD CONSTRAINT ${N} (?:UNIQUE|PRIMARY KEY) USING INDEX @`), (t, index) => `Turn the index ${index} into a rule on ${t}`],
  [re("ALTER (?:COLUMN )?@ SET NOT NULL"), (t, col) => `Make ${t}.${col} required`],
  [re("ALTER (?:COLUMN )?@ DROP NOT NULL"), (t, col) => `Make ${t}.${col} optional`],
  [re("ALTER (?:COLUMN )?@ SET DEFAULT .+"), (t, col) => `Set the default value of ${t}.${col}`],
  [re("ALTER (?:COLUMN )?@ DROP DEFAULT"), (t, col) => `Remove the default value of ${t}.${col}`],
  [re("ALTER (?:COLUMN )?@ (?:SET DATA )?TYPE .+"), (t, col) => `Change the type of ${t}.${col}`],
  [re("RENAME CONSTRAINT @ TO @"), (t, from, to) => `Rename the rule ${from} to ${to}`],
  [re("RENAME (?:COLUMN )?@ TO @"), (t, from, to) => `Rename ${t}.${from} to ${to}`],
  [re("DROP (?:COLUMN )?(?:IF EXISTS )?(?!CONSTRAINT)@"), (t, col) => `Remove the column ${t}.${col}`],
  [re("ADD (?:COLUMN )?(?:IF NOT EXISTS )?@ ([a-z]+)"), (t, col, type) => `Add a new column, ${t}.${col} (${type})`],
  [re("ADD COLUMN (?:IF NOT EXISTS )?@ .+"), (t, col) => `Add a new column, ${t}.${col}`],
];

// pieces turns a statement into single actions, so each can look at what comes before and after it.
function pieces(sql) {
  const s = tidy(sql), m = s.match(re("ALTER TABLE (?:IF EXISTS )?(?:ONLY )?@ (.+)"));
  return m ? split(m[2]).map(action => ({ table: m[1], action })) : [{ action: s }];
}

function sets(table, set) {
  const parts = split(set).map(x => x.match(re("@ = (.+)")));
  if (!parts.every(Boolean)) return null;
  return { cols: parts.map(p => `${table}.${p[1]}`), same: parts.every(p => p[1] === p[2]) };
}

function sentence({ table, action }, alone, before, after) {
  let m;
  const makes = (all, name) => all.some(p => new RegExp(`^(CREATE (UNIQUE )?INDEX (CONCURRENTLY )?(IF NOT EXISTS )?|ADD CONSTRAINT )${name} `).test(p.action));
  if ((m = action.match(re("DROP (INDEX|CONSTRAINT) (?:CONCURRENTLY )?(IF EXISTS )?@")))) {
    const thing = m[1] === "INDEX" ? "index" : "rule";
    if (makes(before, m[3])) return `Remove the temporary ${thing}`;
    return m[2] && makes(after, m[3]) ? "Clear anything left over from an earlier try" : `Remove the ${thing} ${m[3]}`;
  }
  if (table) {
    if (/^VALIDATE CONSTRAINT /.test(action)) return `Check the rows already in ${table}${alone ? ", while the app keeps reading and writing" : ""}`;
    for (const [pattern, say] of actions) if ((m = action.match(pattern))) return say(table, ...m.slice(1));
    return `Change the table ${table}. See the SQL`;
  }
  if ((m = action.match(re(`CREATE (UNIQUE )?INDEX (CONCURRENTLY )?(IF NOT EXISTS )?(?:@ )?ON @ (?:USING ${N} )?\\((.+)`)))) {
    const [, unique, quietly, maybe, name, on, rest] = m, cols = rest.match(/^([^()]+)\)/)?.[1];
    if (maybe && name === `${on}_pkey`) return `Ask for an index ${on} should already have. If it does, this step only waits for its turn`;
    return `Build ${unique ? "a unique index" : "an index"} on ${/\) WHERE /.test(rest) ? "some rows of " : ""}${on}${cols ? ` (${cols})` : ""}${quietly ? " while the app keeps writing" : ". This blocks writes until it is done"}`;
  }
  if ((m = action.match(re("ALTER INDEX (?:IF EXISTS )?@ RENAME TO @")))) return `Rename the index ${m[1]} to ${m[2]}`;
  if ((m = action.match(re(`UPDATE @(?: ${N})? SET (.+)`)))) {
    const end = outside(m[2]).search(/ (WHERE|FROM) /), set = sets(m[1], end < 0 ? m[2] : m[2].slice(0, end));
    if (set) return set.same ? `Rewrite rows of ${m[1]} with the values they already have` : `Update ${list(set.cols)} in ${end < 0 ? "every row" : "every matching row"}, all at once`;
  }
  if ((m = action.match(re("DELETE FROM @ .+")))) return `Delete the matching rows of ${m[1]}`;
  return "Run a statement. See the SQL";
}

// planSteps gives each step of a plan as sentences and as the SQL that runs.
export function planSteps(plan) {
  const ops = ["expand", "overlap", "contract"].flatMap(stage => plan[stage] ?? []);
  const all = ops.flatMap((o, step) => (o.statements ?? []).flatMap(pieces).map(p => ({ ...p, step })));
  return ops.map((o, step) => {
    const say = [], sql = [], mine = all.filter(p => p.step === step), alone = mine.every(p => p.action.startsWith("VALIDATE "));
    if (o.drop_sync_on) {
      say.push(`Stop copying changes between the old and new columns of ${o.drop_sync_on}`);
      sql.push(`-- remove the copying trigger from ${o.drop_sync_on}`);
    }
    if (o.kind === "sync_columns") {
      say.push(`Keep ${o.table}.${o.column_a} and ${o.table}.${o.column_b} the same while both are in use`);
      sql.push(`-- a trigger copies ${o.table}.${o.column_a} and ${o.table}.${o.column_b} both ways`);
    }
    if (o.kind === "backfill") {
      const set = sets(o.table, tidy(o.set_sql));
      say.push(`Update ${set ? list(set.cols) : o.table} in small batches, so other work can get in between`);
      sql.push(`-- ${o.batch_size.toLocaleString("en")} ids at a time\nUPDATE ${o.table} SET ${o.set_sql}${o.where_sql ? `\nWHERE ${o.where_sql}` : ""};`);
    }
    all.forEach((p, i) => { if (p.step === step) say.push(sentence(p, alone, all.slice(0, i), all.slice(i + 1))); });
    sql.push(...(o.statements ?? []).map(s => `${s};`));
    if (o.lock_timeout_ms) sql.unshift(`-- gives up on a busy table after ${o.lock_timeout_ms.toLocaleString("en")} ms, up to ${o.max_tries} ${o.max_tries === 1 ? "try" : "tries"}`);
    return { say: [...new Set(say)], retries: o.lock_timeout_ms > 0 && o.max_tries > 1, sql: sql.join("\n") };
  });
}

// ---------- attacks ----------

// some names a number of rows: 1 gives "an order", 3 gives "3 orders", { upTo: 5000 } gives "up to 5,000 orders".
function some(table, n) {
  if (n === 1) { const s = table.replace(/s$/, ""); return s === table ? `a row of ${table}` : `${/^[aeiou]/.test(s) ? "an" : "a"} ${s}`; }
  const things = table.endsWith("s") ? table : `rows of ${table}`;
  return n?.upTo ? `up to ${big(n.upTo)} ${things}` : n ? `${big(n)} ${things}` : things;
}
const span = m => Number(m[2]) - Number(m[1]) + 1;
const series = s => [...s.matchAll(/generate_series\((-?\d+)(?:::\w+)?, (-?\d+)(?:::\w+)?\)/g)].reduce((n, m) => n * span(m), 1);

function matching(sql) {
  const where = sql.slice(outside(sql).search(/ WHERE /)).replace(/ (FOR (NO KEY )?(UPDATE|SHARE)|LIMIT|ORDER BY).*$/, "").replace(/^ WHERE /, "").replace(/\b[a-z]\.(?=id\b)/g, "");
  let m;
  if (!/ WHERE /.test(outside(sql))) return null;
  if (/^id = -?\d+$/.test(where)) return 1;
  if ((m = where.match(/^id IN \(([-\d, ]+)\)$/))) return m[1].split(",").length;
  if ((m = where.match(/^id BETWEEN (-?\d+) AND (-?\d+)$/)) && span(m) > 1) return { upTo: span(m) };
  return null;
}

// insert reads an INSERT: which table, how many rows, and the values of the ref column if there are any.
function insert(sql) {
  const m = tidy(sql).match(re("INSERT INTO @ \\(([^()]+)\\) (.+)"));
  if (!m) return null;
  const col = m[2].split(", ").indexOf("ref"), rest = m[3].slice(0, (outside(m[3]) + " ON CONFLICT").search(/ ON CONFLICT/));
  if (rest.startsWith("VALUES ")) {
    const rows = split(rest.slice(7)).map(r => split(r.slice(1, -1)));
    return { table: m[1], n: rows.length, refs: col < 0 ? [] : rows.map(r => r[col]).filter(r => /^'/.test(r)) };
  }
  if (/^SELECT\b.*\b(max|min|sum|count|avg)\(/.test(rest)) return { table: m[1], n: 1, refs: [] };
  if (/generate_series/.test(rest)) return { table: m[1], n: / WHERE /.test(outside(rest)) ? null : series(rest), refs: [] };
  return { table: m[1], n: matching(rest), copy: true, refs: [] };
}

// does says what one statement of an attack does, or "" if it does nothing worth saying.
function does(sql, setup) {
  const s = tidy(sql), i = insert(s);
  if (i) {
    if (i.copy) return `copies ${some(i.table, i.n === 1 ? 1 : i.n)}`;
    if (i.refs.some(r => setup.includes(r))) return `adds ${i.n === 1 ? some(i.table, 1).replace(/^an? /, "another ") : some(i.table, i.n)} with the same reference`;
    return `adds ${some(i.table, i.n)}${i.refs.length > 1 && new Set(i.refs).size === 1 ? " that share one reference" : ""}`;
  }
  const m = s.match(re("(?:(INSERT) INTO|(UPDATE)(?: ONLY)?|(DELETE) FROM(?: ONLY)?) @\\b.*"));
  if (m) return `${m[1] ? "adds" : m[2] ? "edits" : "deletes"} ${some(m[4], m[1] ? null : matching(s))}`;
  if (!/^(SELECT|WITH)\b/.test(s)) return "changes some data";
  const table = outside(s).match(new RegExp(` FROM (${N})(?!\\w|\\()`))?.[1], n = matching(s);
  if (/ FOR (NO KEY )?(UPDATE|SHARE)/.test(outside(s))) return table ? `locks ${some(table, n)}` : "locks some rows";
  const whole = table && !/ (WHERE|LIMIT) /.test(outside(s)) && /\b(count|sum|max|min|avg|md5)\(/.test(s);
  if (series(s) >= 1e6 || whole || (n?.upTo >= 1e5 && /\b(sum|count|md5)\(/.test(s))) return "runs a slow report";
  return table ? `reads ${some(table, null)}` : "";
}

// attackInWords says what an attack does while the migration runs.
export function attackInWords(a) {
  const setup = (a.setup ?? []).map(insert).filter(Boolean), refs = setup.flatMap(i => i.refs), out = [];
  const sessions = (a.sessions ?? []).map(s => {
    const verbs = [...new Set((s.statements ?? []).map(q => does(q, refs)))].filter(Boolean), ms = s.hold_ms;
    const time = ms >= 1000 ? `${ms / 1000} second${ms === 1000 ? "" : "s"}` : `${ms} ms`;
    if (ms > 0) verbs.push(`waits ${time}${!verbs.length ? "" : s.end === "commit" ? " before saving" : ", then cancels"}`);
    return list(verbs);
  }).filter(Boolean);
  const imports = setup.filter(i => i.n >= 1000), quiet = !/adds|edits|deletes|copies|locks/.test(sessions.join()), same = sessions.join().includes("same reference");
  const first = imports.length ? imports : quiet || same ? setup : [];
  if (first.length) {
    const many = first.length > 1 || first[0].n !== 1;
    out.push(`First, ${list([...new Set(first.map(i => some(i.table, i.n)))])} ${many ? "are" : "is"} ${imports.length ? "imported" : "added"}.`);
  }
  if (sessions.length === 1) out.push(`While the migration runs, another program repeatedly ${sessions[0]}.`);
  if (sessions.length > 1) out.push(`While the migration runs, another program repeats this: it ${sessions.join("; then it ")}.`);
  // Each step can be killed once, however many times the attack lists it.
  const kills = new Set((a.kills ?? []).map(k => `${k.stage} ${k.operation}`)).size;
  if (kills) out.push(`The migration may ${out.length ? "also " : ""}be killed and restarted ${kills === 1 ? "once" : kills === 2 ? "up to twice" : `up to ${kills} times`}.`);
  return out.join(" ");
}
