const $ = id => document.getElementById(id);
const el = (tag, props = {}, ...kids) => {
  const n = Object.assign(document.createElement(tag), props);
  n.append(...kids.filter(k => k != null));
  return n;
};

let cases = [], picked = "", source = null, view = null;

// ---------- start ----------

async function refresh() {
  try {
    const s = await (await fetch("api/state")).json();
    if (!cases.length) drawCases(s.cases);
    $("go").disabled = !s.online;
    $("runner").textContent = s.online ? "The live runner is ready." : "The live runner is offline. Recorded runs below are real runs, played back.";
    if (!s.online && !view) $("past").open = true;
    $("kill").hidden = !(view && view.live && s.online);
    drawRuns(s.runs);
  } catch {
    $("runner").textContent = "Cannot reach the site. Retrying.";
  }
}

function drawCases(list) {
  cases = list;
  picked = list[0].name;
  $("cases").replaceChildren(...list.map((c, i) => el("label", {},
    el("input", { type: "radio", name: "case", value: c.name, checked: i === 0, onchange: () => { picked = c.name; } }),
    el("b", { textContent: c.title }), el("code", { textContent: c.change }))));
}

const words = { passed: "a plan survived", not_solved: "no plan survived", infrastructure_failure: "stopped early" };
const benchmarkTitles = { "unique-index": "Add a unique index to 3,000,000 orders" };
const title = name => cases.find(c => c.name === name)?.title ?? benchmarkTitles[name] ?? name;

function drawRuns(runs) {
  if (!runs.length) return $("runs").replaceChildren(el("li", { className: "soft", textContent: "No runs yet." }));
  $("runs").replaceChildren(...runs.map(r => {
    const isRecorded = r.id.startsWith("recorded-");
    return el("li", {}, el("button", { className: "link", textContent: title(r.case), onclick: () => watch(r) }),
      ` ${isRecorded ? "recorded, " : ""}${r.outcome ? words[r.outcome.result] : "running now"}`);
  }));
}

$("go").onclick = async () => {
  $("go").disabled = true;
  const resp = await fetch("api/runs", { method: "POST", body: JSON.stringify({ case: picked }) });
  if (!resp.ok) { $("runner").textContent = await resp.text(); $("go").disabled = false; return; }
  const { id } = await resp.json();
  watch({ id, case: picked, outcome: null });
};

$("kill").onclick = async () => {
  const resp = await fetch("api/kill", { method: "POST" });
  $("now").textContent = resp.ok ? "Killing the worker process." : await resp.text();
};

// ---------- following a run ----------

const wait = ms => new Promise(r => setTimeout(r, ms));

function watch(run) {
  source?.close();
  const v = view = { ...run, live: !run.outcome, attempts: [{ n: 0 }], rehearsals: [], shown: null, pinned: false, started: 0, usd: 0, calls: 0, hurry: false };
  $("run").hidden = false;
  $("skip").hidden = v.live;
  $("kill").hidden = !v.live;
  $("run-h").textContent = title(run.case) + (v.live ? "" : run.id.startsWith("recorded-") ? " (recorded run)" : " (earlier run)");
  $("now").textContent = v.live ? "Waiting for the runner." : "";
  $("story").replaceChildren();
  drawScore(v);
  drawChart(v);
  $("run").scrollIntoView({ behavior: matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth" });

  const queue = [];
  let ended = false;
  source = new EventSource(`api/runs/${encodeURIComponent(run.id)}/events`);
  const es = source;
  es.onmessage = m => queue.push(JSON.parse(m.data));
  es.addEventListener("end", () => { ended = true; es.close(); });
  $("skip").onclick = () => { v.hurry = true; $("skip").hidden = true; };

  // Live events show as they arrive. A finished run plays back about ten times faster than it happened.
  (async () => {
    let last = 0;
    while (view === v) {
      const e = queue.shift();
      if (!e) {
        if (ended) { $("skip").hidden = true; $("kill").hidden = true; return; }
        await wait(100);
        continue;
      }
      const at = Date.parse(e.at);
      if (!v.live && !v.hurry && last) await wait(Math.min(1500, (at - last) / 10));
      if (view !== v) return;
      last = at;
      show(v, e.kind, e.body);
    }
  })();
}

const story = (cls, heading, ...kids) => {
  const li = el("li", { className: cls }, el("h3", { textContent: heading }), ...kids);
  $("story").append(li);
  return li;
};
const para = (text, className = "") => el("p", { textContent: text, className });

function newRehearsal(v, name) {
  const r = { name, plan: v.attempts.length - 1, buckets: [] };
  v.rehearsals.push(r);
  if (!v.pinned) { v.shown = r; drawChart(v); }
  return r;
}

function chartButton(v, r) {
  return el("button", { className: "link", textContent: "Show its traffic", onclick: () => { v.pinned = true; v.shown = r; drawChart(v); $("chart").scrollIntoView({ block: "center" }); } });
}

const capital = s => s.charAt(0).toUpperCase() + s.slice(1);
const count = (n, thing) => `${n} ${thing}${n === 1 ? "" : "s"}`;
const planName = n => n === 0 ? "the original migration" : `plan ${n}`;

function show(v, kind, b) {
  switch (kind) {
    case "Queued": return;
    case "StepStarted": {
      if (v.started) story("", "The worker was killed and restarted", para("It read the saved log and repeated only the step it was on, on a fresh database."));
      v.started++;
      const [what, ...rest] = b.step.split(": ");
      const detail = rest.join(": ");
      if (what === "rehearse") v.current = newRehearsal(v, detail);
      $("now").textContent = {
        rehearse: `Testing ${planName(v.attempts.length - 1)} against: ${detail}.`,
        "check fairness": `Checking that the attack is fair: ${detail}.`,
        "ask planner": "The Planner is reading the evidence and writing a plan.",
        "ask attacker": "The Attacker is studying the plan for weak spots.",
      }[what] ?? b.step;
      return;
    }
    case "StepFailed":
      v.started = 0;
      story("", "Could not measure, trying again", para(b.reason, "soft"));
      return;
    case "ModelCalled": v.usd += b.call.usd; v.calls++; drawScore(v); return;
    case "Measured":
      if (v.current) { v.current.buckets.push(b.bucket); if (v.shown === v.current && !v.hurry) drawChart(v); }
      return;
    case "PlanProposed": {
      v.started = 0;
      v.attempts.push({ n: v.attempts.length });
      v.pinned = false;
      const lines = ["expand", "overlap", "contract"].flatMap(s => (b.proposal.plan[s] ?? []).map(o => `${s.padEnd(9)} ${opText(o)}`));
      story("planner", `Planner: plan ${v.attempts.length - 1}`, para(b.proposal.rationale),
        el("details", {}, el("summary", { textContent: `See the ${lines.length} steps` }), el("pre", { textContent: lines.join("\n") })));
      return;
    }
    case "PlanRefused":
      v.started = 0;
      v.attempts.push({ n: v.attempts.length });
      story("lost", `Plan ${v.attempts.length - 1} was refused before running`, para(b.reason));
      return;
    case "AttacksProposed":
      v.started = 0;
      story("attacker", `Attacker: ${b.attacks.length} ideas against plan ${v.attempts.length - 1}`,
        el("ul", {}, ...b.attacks.map(a => el("li", {}, el("b", { textContent: a.name }), para(a.why)))));
      return;
    case "AttacksRefused":
      v.started = 0;
      story("attacker", "The Attacker's ideas could not be used", para(b.reason, "soft"));
      return;
    case "Rehearsed": {
      v.started = 0;
      const r = b.report, plan = v.attempts.at(-1);
      plan.failed = Math.max(plan.failed ?? 0, r.app_queries_failed);
      plan.stall = Math.max(plan.stall ?? 0, r.worst_read_stall_ms, r.worst_write_stall_ms);
      const mine = v.current;
      story(r.pass ? "" : "lost", `${capital(planName(v.attempts.length - 1))} against: ${b.attack.name}`,
        el("p", {}, el("span", { className: r.pass ? "held" : "broke", textContent: r.pass ? "Held. " : r.harmed ? "Broke the app. " : "Gave up safely. " }),
          r.pass ? `${r.app_queries_ok} queries answered, none failed, longest pause ${Math.max(r.worst_read_stall_ms, r.worst_write_stall_ms)} ms.` : (r.findings ?? []).join("; ") + "."),
        chartButton(v, mine));
      if (v.shown === mine) drawChart(v);
      drawScore(v);
      return;
    }
    case "AttackVoid": v.started = 0; story("", "That attack does not count", para(b.reason, "soft")); return;
    case "AttackFair": v.started = 0; story("attacker", "The attack is fair", para("It does no harm without the migration or after it. Running it again to be sure.")); return;
    case "Finished": {
      const o = b.outcome;
      const text = {
        passed: o.attempt === 0 ? "The original migration survived everything. No plan needed." : `Plan ${o.attempt} survived every attack, and the Attacker ran out of ideas.`,
        not_solved: `Not solved: ${o.reason}.`,
        infrastructure_failure: `Stopped early: ${o.reason}. Plan ${o.attempt} was neither passed nor failed.`,
      }[o.result];
      $("now").textContent = text;
      story(o.result === "passed" ? "" : "lost", o.result === "passed" ? "Survived every attack" : "Finished", para(text));
      drawChart(v);
      drawScore(v);
      refresh();
    }
  }
}

function opText(o) {
  const lock = o.lock_timeout_ms ? `   [gives up a lock after ${o.lock_timeout_ms} ms, up to ${o.max_tries} tries]` : "";
  if (o.kind === "sync_columns") return `keep ${o.table}.${o.column_a} and ${o.table}.${o.column_b} equal${lock}`;
  if (o.kind === "backfill") return `UPDATE ${o.table} SET ${o.set_sql}${o.where_sql ? ` WHERE ${o.where_sql}` : ""}, ${o.batch_size} ids at a time${lock}`;
  return [o.drop_sync_on && `stop syncing ${o.drop_sync_on}`, ...(o.statements ?? [])].filter(Boolean).join(";\n          ") + lock;
}

function drawScore(v) {
  const first = v.attempts[0], last = v.attempts.at(-1);
  const pair = (label, a) => [`Worst for ${label}`, a.failed == null ? "–" : `${a.failed} failed`, a.stall == null ? "not tested yet" : `longest pause ${a.stall} ms`];
  const cells = [pair("the original", first)];
  if (last !== first) cells.push(pair(planName(last.n), last));
  cells.push(["Plans written", String(v.attempts.length - 1), count(v.rehearsals.length, "rehearsal")], ["AI cost", `$${v.usd.toFixed(2)}`, count(v.calls, "call")]);
  $("score").replaceChildren(...cells.map(([t, d, s]) => el("div", {}, el("dt", { textContent: t }), el("dd", { textContent: d }, el("small", { textContent: s })))));
}

// ---------- chart ----------

const svg = (tag, attrs, text) => {
  const n = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [k, x] of Object.entries(attrs)) n.setAttribute(k, x);
  if (text != null) n.textContent = text;
  return n;
};

function drawChart(v) {
  const r = v.shown, box = $("chart"), W = box.clientWidth || 600, H = 170, left = 34, foot = 22, top = 8;
  const data = r?.buckets ?? [];
  $("chart-h").textContent = r ? `App queries: ${planName(r.plan)}, ${r.name}` : "App queries during this rehearsal";
  $("tip").textContent = "";
  const end = Math.max(10, data.at(-1)?.at_s ?? 0), peak = Math.max(50, ...data.map(d => d.ok + d.failed));
  const x = s => left + (s / end) * (W - left), y = n => H - foot - (n / peak) * (H - foot - top);
  const parts = [];
  const half = Math.round(peak / 20) * 10 || 10;
  for (const n of [half, half * 2].filter(n => n <= peak)) parts.push(svg("line", { x1: left, x2: W, y1: y(n), y2: y(n) }), svg("text", { x: left - 6, y: y(n) + 4, "text-anchor": "end" }, n));
  const every = [2, 5, 10, 20, 30, 60].find(s => end / s <= 8) ?? 60;
  for (let s = 0; s <= end; s += every) parts.push(svg("text", { x: x(s), y: H - 4, "text-anchor": s === 0 ? "start" : x(s) > W - 16 ? "end" : "middle" }, `${s} s`));
  const w = Math.max(1, (W - left) / (end * 4) - 1);
  data.forEach(d => {
    const px = x(Math.max(0, d.at_s - .25));
    if (d.ok) parts.push(svg("rect", { class: "ok", x: px, width: w, y: y(d.ok), height: H - foot - y(d.ok) }));
    if (d.failed) parts.push(svg("rect", { class: "bad", x: px, width: w, y: y(d.ok + d.failed), height: y(d.ok) - y(d.ok + d.failed) }));
  });
  parts.push(svg("line", { class: "base", x1: left, x2: W, y1: H - foot, y2: H - foot }));
  box.setAttribute("viewBox", `0 0 ${W} ${H}`);
  box.replaceChildren(...parts);
  box.onpointermove = ev => {
    const s = (ev.offsetX - left) / (W - left) * end;
    const d = data.find(d => d.at_s >= s);
    $("tip").textContent = d ? `${d.at_s.toFixed(1)} s: ${d.ok} answered, ${d.failed} failed. ${d.doing}` : "";
  };
  box.onpointerleave = () => { $("tip").textContent = ""; };
}
addEventListener("resize", () => view && drawChart(view));

refresh();
setInterval(refresh, 5000);
