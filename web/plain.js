// Puts plans and attacks into everyday words. The words come from what will run, never from the AI's description of it.

const later = "Rows already there are not checked yet";

// Each entry is a pattern for one ALTER TABLE action and what it does to the table t.
const actions = [
  [/^ADD CONSTRAINT \S+ FOREIGN KEY \((.+?)\) REFERENCES (\S+).* NOT VALID$/, (t, col, to) => `Link ${t}.${col} to ${to}, for new rows only. ${later}`],
  [/^ADD CONSTRAINT \S+ FOREIGN KEY \((.+?)\) REFERENCES (\S+)/, (t, col, to) => `Link ${t}.${col} to ${to} and check every row at once`],
  [/^ADD CONSTRAINT \S+ CHECK \((\S+) IS NOT NULL\) NOT VALID$/, (t, col) => `Require ${t}.${col}, for new rows only. ${later}`],
  [/^ADD CONSTRAINT \S+ CHECK \((.+)\) NOT VALID$/, (t, rule) => `Add the rule “${rule}” to ${t}, for new rows only. ${later}`],
  [/^ADD CONSTRAINT \S+ CHECK \((.+)\)$/, (t, rule) => `Add the rule “${rule}” to ${t} and check every row at once`],
  [/^ADD CONSTRAINT \S+ .*USING INDEX (\S+)/, (t, index) => `Turn the index ${index} into a rule on ${t}`],
  [/^VALIDATE CONSTRAINT/, t => `Check the rows already in ${t}, while the app keeps reading and writing`],
  [/^ADD (?:COLUMN )?(?:IF NOT EXISTS )?(\S+) (.+)$/, (t, col, type) => `Add a new column, ${t}.${col} (${type})`],
  [/^ALTER (?:COLUMN )?(\S+) SET NOT NULL$/, (t, col) => `Make ${t}.${col} required`],
  [/^ALTER (?:COLUMN )?(\S+) DROP NOT NULL$/, (t, col) => `Make ${t}.${col} optional`],
  [/^ALTER (?:COLUMN )?(\S+) SET DEFAULT (.+)$/, (t, col, value) => `Give ${t}.${col} the default value ${value}`],
  [/^ALTER (?:COLUMN )?(\S+) DROP DEFAULT$/, (t, col) => `Remove the default value of ${t}.${col}`],
  [/^ALTER (?:COLUMN )?(\S+) (?:SET DATA )?TYPE (\S+)/, (t, col, type) => `Change ${t}.${col} to ${type}`],
  [/^RENAME CONSTRAINT (\S+) TO (\S+)$/, (t, from, to) => `Rename the rule ${from} to ${to}`],
  [/^RENAME (?:COLUMN )?(\S+) TO (\S+)$/, (t, from, to) => `Rename ${t}.${from} to ${to}`],
  [/^DROP (?:COLUMN )?(?:IF EXISTS )?(\S+)/, (t, col) => `Remove the column ${t}.${col}`],
];

// split breaks an ALTER TABLE at the commas between actions, not at those inside brackets.
function split(s) {
  const out = [""];
  let depth = 0;
  for (const c of s) {
    depth += c === "(" ? 1 : c === ")" ? -1 : 0;
    if (c === "," && depth === 0) out.push(""); else out[out.length - 1] += c;
  }
  return out.map(x => x.trim());
}

// pieces turns a plan's statements into single actions, so each can look at what comes before and after it.
function pieces(sql) {
  const s = sql.replace(/"/g, "").replace(/\s+/g, " ").trim().replace(/;$/, "");
  const m = s.match(/^ALTER TABLE (?:IF EXISTS )?(?:ONLY )?(\S+) (.+)$/);
  return m ? split(m[2]).map(action => ({ table: m[1], action })) : [{ action: s }];
}

function sentence({ table, action }, before, after) {
  let m;
  const makes = (list, name) => list.some(p => new RegExp(`(INDEX (CONCURRENTLY )?(IF NOT EXISTS )?|ADD CONSTRAINT )${name.replace(/\W/g, "\\$&")} `).test(p.action));
  if ((m = action.match(/^DROP (INDEX|CONSTRAINT) (?:CONCURRENTLY )?(?:IF EXISTS )?(\S+)/))) {
    const thing = m[1] === "INDEX" ? "index" : "rule";
    if (makes(after, m[2])) return "Clear anything left over from an earlier try";
    return makes(before, m[2]) ? `Remove the temporary ${thing}` : `Remove the ${thing} ${m[2]}`;
  }
  if (table) {
    for (const [re, say] of actions) if ((m = action.match(re))) return say(table, ...m.slice(1));
    return `Change the table ${table}`;
  }
  if ((m = action.match(/^CREATE (UNIQUE )?INDEX (CONCURRENTLY )?(IF NOT EXISTS )?(\S+) ON (\S+) (?:USING \S+ )?\((.+?)\)( WHERE)?/))) {
    if (m[3] && m[4] === `${m[5]}_pkey`) return m[2] ? `Wait for a turn on ${m[5]}. Nothing is changed` : `Wait until no one is changing ${m[5]}. Nothing is changed yet`;
    return `Build ${m[1] ? "a unique index" : "an index"} on ${m[7] ? "some rows of " : ""}${m[5]} (${m[6]})${m[2] ? " while the app keeps writing" : ". This blocks writes until it is done"}`;
  }
  if ((m = action.match(/^ALTER INDEX (?:IF EXISTS )?(\S+) RENAME TO (\S+)$/))) return `Rename the index ${m[1]} to ${m[2]}`;
  if ((m = action.match(/^UPDATE (?:ONLY )?(\S+)(?: (?:AS )?\S+)? SET (\S+) = (\S+)/)))
    return m[2] === m[3] ? `Rewrite the matching rows of ${m[1]}, all at once` : `Update ${m[1]}.${m[2]} in every matching row, all at once`;
  if ((m = action.match(/^DELETE FROM (\S+)/))) return `Delete the matching rows of ${m[1]}`;
  return "Run one more statement";
}

// planSteps gives each step of a plan as sentences and as the SQL that runs.
export function planSteps(plan) {
  const ops = ["expand", "overlap", "contract"].flatMap(stage => plan[stage] ?? []);
  const all = ops.flatMap((o, step) => (o.statements ?? []).flatMap(pieces).map(p => ({ ...p, step })));
  return ops.map((o, step) => {
    const say = [], sql = [];
    if (o.drop_sync_on) {
      say.push(`Stop copying changes between the old and new columns of ${o.drop_sync_on}`);
      sql.push(`-- remove the copying trigger from ${o.drop_sync_on}`);
    }
    if (o.kind === "sync_columns") {
      say.push(`Keep ${o.table}.${o.column_a} and ${o.table}.${o.column_b} the same while both are in use`);
      sql.push(`-- a trigger copies ${o.table}.${o.column_a} and ${o.table}.${o.column_b} both ways`);
    }
    if (o.kind === "backfill") {
      say.push(`Update ${o.table}.${o.set_sql.split("=")[0].trim()} in small batches, so other work can get in between`);
      sql.push(`-- ${o.batch_size.toLocaleString("en")} ids at a time\nUPDATE ${o.table} SET ${o.set_sql}${o.where_sql ? `\nWHERE ${o.where_sql}` : ""};`);
    }
    all.forEach((p, i) => { if (p.step === step) say.push(sentence(p, all.slice(0, i), all.slice(i + 1))); });
    sql.push(...(o.statements ?? []).map(s => `${s};`));
    if (o.lock_timeout_ms) sql.unshift(`-- gives up on a busy table after ${o.lock_timeout_ms.toLocaleString("en")} ms, up to ${o.max_tries} ${o.max_tries === 1 ? "try" : "tries"}`);
    return { say: [...new Set(say)], retries: o.lock_timeout_ms > 0 && o.max_tries > 1, sql: sql.join("\n") };
  });
}

const big = n => n >= 1e6 ? `${n / 1e6} million` : n.toLocaleString("en");
const one = table => { const s = table.replace(/s$/, ""); return `${/^[aeiou]/.test(s) ? "an" : "a"} ${s}`; };
const rows = s => Number(s.match(/generate_series\(1, (\d+)\)/)?.[1] ?? 1);

// does says what one statement of an attack does, or "" if it only waits.
function does(sql, setup) {
  const s = sql.replace(/\s+/g, " "), table = s.match(/(?:INTO|UPDATE|FROM) ([a-z_]+)(?![a-z_(])/)?.[1];
  const single = /WHERE (\w+\.)?id = -?\d+/.test(s);
  if (/^INSERT/.test(s)) {
    const n = Math.max(rows(s), s.split("), (").length), texts = s.match(/'[^']+'/g) ?? [];
    if (/\(.*\bref\b.*\) VALUES/.test(s) && texts.some(t => setup.some(x => x.includes(t)))) return `adds ${one(table).replace(/^an? /, "another ")} with the same reference`;
    return n > 1 ? `adds ${big(n)} ${table}` : `adds ${one(table)}`;
  }
  if (/^UPDATE/.test(s)) return single ? `edits ${one(table)}` : `edits many ${table}`;
  if (/^DELETE/.test(s)) return single ? `deletes ${one(table)}` : `deletes ${table}`;
  if (/FOR (NO KEY )?(UPDATE|SHARE)/.test(s)) return `locks ${single ? one(table) : table}`;
  if (/generate_series|sum\(|count\(|max\(|md5/.test(s)) return "runs a slow report";
  return table ? `reads ${table}` : "";
}
const list = a => a.length < 2 ? a.join("") : `${a.slice(0, -1).join(", ")} and ${a.at(-1)}`;

// attackInWords says what an attack does while the migration runs.
export function attackInWords(a) {
  const out = [];
  const imports = (a.setup ?? []).filter(s => rows(s) >= 1000).map(s => `${big(rows(s))} ${s.match(/INTO (\S+)/)[1]}`);
  const small = [...new Set((a.setup ?? []).map(s => s.match(/INTO (\S+)/)[1]))];
  (a.sessions ?? []).forEach((s, i) => {
    const verbs = [...new Set(s.statements.map(q => does(q, a.setup ?? [])))].filter(Boolean), secs = Math.round(s.hold_ms / 1000);
    const who = i ? "Then it" : "While the migration runs, another program";
    const time = secs ? `${secs} second${secs === 1 ? "" : "s"}` : "";
    if (time) verbs.push(`waits ${time}${!verbs.length ? "" : s.end === "commit" ? " before saving" : ", then cancels"}`);
    if (verbs.length) out.push(`${who} ${list(verbs)}.`);
  });
  if (imports.length) out.unshift(`First, ${list(imports)} are imported.`);
  else if (out.some(s => s.includes("the same reference"))) out.unshift(`First, ${one(small[0])} is added.`);
  else if (!out.length && small.length) out.push(`First, some extra ${list(small)} are added.`);
  const kills = (a.kills ?? []).length;
  if (kills) out.push(`The migration is ${out.length ? "also " : ""}killed and restarted ${["", "once", "twice"][kills] ?? `${kills} times`}.`);
  return out.join(" ");
}
